package gsm0348

import (
	"context"
	"crypto/subtle"
	"errors"
	"fmt"
)

// IEI values of the SMS user data header (TS 23.040 9.2.3.24).
const (
	IEICommandPacket  = 0x70 // CPI, command packet
	IEIResponsePacket = 0x71 // RPI, response packet
)

// SplitResponseUD separates a PoR's SMS user data into its user data header
// and the response packet. If ud does not start with a UDH containing the
// response packet identifier (IEI 0x71), udh is nil and packet is ud (a
// response packet whose UDH was already removed upstream).
func SplitResponseUD(ud []byte) (udh, packet []byte) {
	if len(ud) < 3 {
		return nil, ud
	}
	udhl := int(ud[0])
	if udhl < 2 || 1+udhl > len(ud) {
		return nil, ud
	}
	for i := 1; i+1 < 1+udhl; {
		iei, l := ud[i], int(ud[i+1])
		if i+2+l > 1+udhl {
			return nil, ud
		}
		if iei == IEIResponsePacket {
			return ud[:1+udhl], ud[1+udhl:]
		}
		i += 2 + l
	}
	return nil, ud
}

// ParseResponsePacket parses a response packet (TS 102 225 5.2, TS 31.115
// 4.4). ud is the SMS user data, with or without its UDH:
//
//	[UDH 02 71 00] RPL(2) RHL(1) TAR(3) | CNTR(5) PCNTR(1) RSC(1) RC/CC/DS data padding
//
// When PoRCiphered is set everything after TAR is deciphered with cipherKey.
// When PoRCertMode is RC or CC it is verified; the RC/CC covers UDHL, IEIa,
// IEIDLa, RPL, RHL, TAR, CNTR, PCNTR, RSC, the data and the padding.
//
// A card that cannot authenticate a command may answer without any security
// (TS 102 225 4.1 item 4). If the secured parse fails, a packet without an
// RC/CC/DS field (RHL 10) that carries an error status (01 to 0A) is
// returned as such, with Authenticated=false. Anything else that fails the
// profile's security is an error.
func (sp *SecurityProfile) ParseResponsePacket(ud []byte, cipherKey, signKey []byte) (*ResponsePacket, error) {
	return sp.parseResponse(ud, func(data []byte) ([]byte, error) {
		return cbcDecrypt(sp.KIcAlgo, sp.KIcMode, cipherKey, data)
	}, func(data []byte) ([]byte, error) {
		return computeMAC(sp.KIDAlgo, sp.KIDMode, signKey, data)
	})
}

// ParseResponsePacketWithProvider parses a response packet using a
// CryptoProvider for CC verification. Deciphering a ciphered PoR needs a
// decrypt operation the provider interface does not offer yet.
func (sp *SecurityProfile) ParseResponsePacketWithProvider(ud []byte, cardID string, provider CryptoProvider) (*ResponsePacket, error) {
	decrypt := func([]byte) ([]byte, error) {
		return nil, errors.New("gsm0348: ciphered PoR needs a decrypting CryptoProvider")
	}
	mac := func(data []byte) ([]byte, error) {
		return provider.ComputeMAC(context.Background(), cardID,
			algoName(sp.KIDAlgo, sp.KIDMode), macModeName(sp.KIDAlgo, sp.KIDMode), data)
	}
	return sp.parseResponse(ud, decrypt, mac)
}

func (sp *SecurityProfile) parseResponse(ud []byte, decrypt, mac func([]byte) ([]byte, error)) (*ResponsePacket, error) {
	udh, pkt := SplitResponseUD(ud)
	if len(pkt) < 6 {
		return nil, fmt.Errorf("gsm0348: response packet too short (%d)", len(pkt))
	}
	rpl := int(pkt[0])<<8 | int(pkt[1])
	if len(pkt) < 2+rpl {
		return nil, fmt.Errorf("gsm0348: response packet truncated: RPL=%d but %d bytes follow", rpl, len(pkt)-2)
	}
	// RPL counts RHL, the header and the data (TS 31.115 4.4): at least
	// RHL and TAR, and never less than the header RHL announces.
	if rpl < 4 {
		return nil, fmt.Errorf("gsm0348: RPL %d shorter than RHL and TAR", rpl)
	}
	pkt = pkt[:2+rpl]
	rhl := int(pkt[2])
	if rhl < 10 {
		return nil, fmt.Errorf("gsm0348: RHL %d shorter than the fixed header", rhl)
	}
	if 1+rhl > rpl {
		return nil, fmt.Errorf("gsm0348: RHL %d exceeds RPL %d", rhl, rpl)
	}

	resp, err := sp.parseSecured(udh, pkt, rhl, decrypt, mac)
	if err == nil {
		return resp, nil
	}
	if (sp.PoRCiphered || sp.PoRCertMode != CertNone) && rhl == 10 {
		if plain, perr := parsePlain(pkt, rhl); perr == nil &&
			plain.StatusCode >= RespRCCCDSFailed && plain.StatusCode <= RespInsufficientSecurityLevel {
			return plain, nil
		}
	}
	return nil, err
}

func (sp *SecurityProfile) parseSecured(udh, pkt []byte, rhl int, decrypt, mac func([]byte) ([]byte, error)) (*ResponsePacket, error) {
	clear := pkt[:6] // RPL RHL TAR
	rest := pkt[6:]
	if sp.PoRCiphered {
		var err error
		rest, err = decrypt(rest)
		if err != nil {
			return nil, fmt.Errorf("gsm0348: decipher PoR: %w", err)
		}
	}
	resp, err := splitResponse(clear, rest, rhl)
	if err != nil {
		return nil, err
	}

	sigLen := rhl - 10
	switch sp.PoRCertMode {
	case CertNone:
		if sigLen != 0 {
			return nil, fmt.Errorf("gsm0348: PoR carries a %d-byte RC/CC/DS but none was requested", sigLen)
		}
	case CertRC, CertCC:
		// The length is fixed: 4 for the CRC-32 RC, ccLen for the CC we
		// sign with. A shorter field would make the check guessable.
		if want := signatureLength(sp.PoRCertMode); sigLen != want {
			return nil, fmt.Errorf("gsm0348: PoR RC/CC is %d bytes, want %d", sigLen, want)
		}
		in := make([]byte, 0, 3+len(clear)+len(rest))
		if len(udh) == 3 {
			in = append(in, udh...)
		} else {
			in = append(in, 0x02, IEIResponsePacket, 0x00)
		}
		in = append(in, clear...)
		in = append(in, rest[:7]...)        // CNTR PCNTR RSC
		in = append(in, rest[7+sigLen:]...) // data + padding
		var want []byte
		if sp.PoRCertMode == CertRC {
			want = computeRC(in)
		} else {
			full, err := mac(in)
			if err != nil {
				return nil, fmt.Errorf("gsm0348: compute PoR CC: %w", err)
			}
			want = full
		}
		if sigLen > len(want) || subtle.ConstantTimeCompare(resp.Signature, want[:sigLen]) != 1 {
			return nil, fmt.Errorf("gsm0348: PoR RC/CC mismatch")
		}
		resp.Authenticated = sp.PoRCertMode == CertCC
	default:
		return nil, fmt.Errorf("gsm0348: PoR DS is not implemented")
	}
	return resp, nil
}

func parsePlain(pkt []byte, rhl int) (*ResponsePacket, error) {
	return splitResponse(pkt[:6], pkt[6:], rhl)
}

// splitResponse decodes CNTR PCNTR RSC RC/CC/DS data from rest (after TAR).
func splitResponse(clear, rest []byte, rhl int) (*ResponsePacket, error) {
	sigLen := rhl - 10
	if len(rest) < 7+sigLen {
		return nil, fmt.Errorf("gsm0348: response header truncated")
	}
	r := &ResponsePacket{PCNTR: rest[5], StatusCode: rest[6]}
	copy(r.TAR[:], clear[3:6])
	copy(r.Counter[:], rest[:5])
	r.Signature = append([]byte(nil), rest[7:7+sigLen]...)
	data := rest[7+sigLen:]
	if int(r.PCNTR) > len(data) {
		return nil, fmt.Errorf("gsm0348: PCNTR %d exceeds the %d data bytes", r.PCNTR, len(data))
	}
	data = data[:len(data)-int(r.PCNTR)]
	if len(data) > 0 {
		r.Data = append([]byte(nil), data...)
	}
	if r.StatusCode == RespOK && len(r.Data) > 0 {
		if c, err := ParseCompactResponse(r.Data); err == nil {
			r.Remote = c
		}
	}
	return r, nil
}

// CompactResponse is a TS 102 226 5.1.2 compact remote response: the number
// of executed commands, the last command's status word and response data.
type CompactResponse struct {
	Executed int
	LastSW   uint16
	LastData []byte
}

// ParseCompactResponse decodes "number of commands, SW1 SW2, data".
func ParseCompactResponse(data []byte) (*CompactResponse, error) {
	if len(data) < 3 {
		return nil, fmt.Errorf("gsm0348: compact response too short (%d)", len(data))
	}
	c := &CompactResponse{
		Executed: int(data[0]),
		LastSW:   uint16(data[1])<<8 | uint16(data[2]),
	}
	if len(data) > 3 {
		c.LastData = append([]byte(nil), data[3:]...)
	}
	return c, nil
}

// Success reports whether the last executed command completed normally
// (SW 90 00, or 91 xx: normal ending with a pending proactive command).
func (c *CompactResponse) Success() bool {
	sw1 := byte(c.LastSW >> 8)
	return sw1 == 0x90 || sw1 == 0x91
}
