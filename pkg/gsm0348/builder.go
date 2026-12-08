package gsm0348

import (
	"context"
	"fmt"
)

// BuildCommandPacket builds a command packet for SMS-PP (TS 31.115 4.2,
// TS 102 225 5.1). The result is the TP-UD after the UDH (02 70 00):
//
//	CPL(2) CHL(1) SPI(2) KIc(1) KID(1) TAR(3) | CNTR(5) PCNTR(1) RC/CC/DS secured-data padding
//
// Everything after TAR is ciphered when SPI1 requests ciphering. The RC/CC is
// computed over CPL, CHL, SPI, KIc, KID, TAR, CNTR, PCNTR, the secured data
// and the cipher padding (TS 31.115 4.2: CPL and CHL are included so the data
// before the RC/CC/DS field is a multiple of 8 octets).
func (sp *SecurityProfile) BuildCommandPacket(in *CommandPacketInput) ([]byte, error) {
	if sp.CertMode == CertDS {
		return nil, fmt.Errorf("gsm0348: digital signature (DS) is not implemented")
	}
	sigLen := sp.signatureLength()

	var padding []byte
	if sp.Ciphered {
		bs := cipherBlockSize(sp.KIcAlgo, sp.KIcMode)
		n := 6 + sigLen + len(in.UserData) // CNTR + PCNTR + RC/CC/DS + data
		if r := n % bs; r != 0 {
			padding = make([]byte, bs-r)
		}
	}

	chl := 13 + sigLen // SPI(2) KIc KID TAR(3) CNTR(5) PCNTR + RC/CC/DS
	cpl := 1 + chl + len(in.UserData) + len(padding)
	if cpl > 0xFFFF {
		return nil, fmt.Errorf("gsm0348: command packet too long (%d)", cpl)
	}

	head := []byte{
		byte(cpl >> 8), byte(cpl),
		byte(chl),
		sp.encodeSPI1(), sp.encodeSPI2(),
		sp.encodeKIc(), sp.encodeKID(),
		in.TAR[0], in.TAR[1], in.TAR[2],
	}
	cntr := append(append([]byte{}, in.Counter[:]...), byte(len(padding)))

	body := make([]byte, 0, len(in.UserData)+len(padding))
	body = append(body, in.UserData...)
	body = append(body, padding...)

	var sig []byte
	if sigLen > 0 {
		sigInput := make([]byte, 0, len(head)+len(cntr)+len(body))
		sigInput = append(sigInput, head...)
		sigInput = append(sigInput, cntr...)
		sigInput = append(sigInput, body...)
		var err error
		sig, err = sp.sign(in, sigInput)
		if err != nil {
			return nil, err
		}
	}

	secured := make([]byte, 0, len(cntr)+len(sig)+len(body))
	secured = append(secured, cntr...)
	secured = append(secured, sig...)
	secured = append(secured, body...)

	if sp.Ciphered {
		var err error
		if in.CryptoProvider != nil {
			secured, err = in.CryptoProvider.Encrypt(context.Background(), in.CardID,
				algoName(sp.KIcAlgo, sp.KIcMode), cipherModeName(sp.KIcAlgo, sp.KIcMode), secured)
		} else {
			secured, err = cbcEncrypt(sp.KIcAlgo, sp.KIcMode, in.CipheringKey, secured)
		}
		if err != nil {
			return nil, fmt.Errorf("gsm0348: encrypt: %w", err)
		}
	}

	return append(head, secured...), nil
}

// sign computes the RC or the (truncated) CC over data.
func (sp *SecurityProfile) sign(in *CommandPacketInput, data []byte) ([]byte, error) {
	switch sp.CertMode {
	case CertRC:
		return computeRC(data), nil
	case CertCC:
		var mac []byte
		var err error
		if in.CryptoProvider != nil {
			mac, err = in.CryptoProvider.ComputeMAC(context.Background(), in.CardID,
				algoName(sp.KIDAlgo, sp.KIDMode), macModeName(sp.KIDAlgo, sp.KIDMode), data)
		} else {
			mac, err = computeMAC(sp.KIDAlgo, sp.KIDMode, in.SigningKey, data)
		}
		if err != nil {
			return nil, fmt.Errorf("gsm0348: compute CC: %w", err)
		}
		if len(mac) < ccLen {
			return nil, fmt.Errorf("gsm0348: MAC too short (%d)", len(mac))
		}
		return mac[:ccLen], nil
	}
	return nil, nil
}

// encodeSPI1: b2b1 RC/CC/DS, b3 ciphering, b5b4 counter.
func (sp *SecurityProfile) encodeSPI1() byte {
	b := byte(sp.CertMode) & 0x03
	if sp.Ciphered {
		b |= 0x04
	}
	b |= (byte(sp.CounterMode) & 0x03) << 3
	return b
}

// encodeSPI2: b2b1 PoR, b4b3 PoR RC/CC/DS, b5 PoR ciphered, b6 PoR via SMS-SUBMIT.
func (sp *SecurityProfile) encodeSPI2() byte {
	b := byte(sp.PoRMode) & 0x03
	b |= (byte(sp.PoRCertMode) & 0x03) << 2
	if sp.PoRCiphered {
		b |= 0x10
	}
	if sp.PoRProtocol == PoRViaSubmit {
		b |= 0x20
	}
	return b
}

// encodeKIc: b8..b5 keyset, b4b3 mode, b2b1 algorithm (TS 102 225 5.1.2).
func (sp *SecurityProfile) encodeKIc() byte {
	return encodeKeyIdentifier(sp.KIcAlgo, sp.KIcMode, sp.KIcKeysetID)
}

// encodeKID: as KIc for a CC (TS 102 225 5.1.3.1); CRC-32 for an RC (5.1.3.2).
func (sp *SecurityProfile) encodeKID() byte {
	if sp.CertMode == CertRC {
		return (sp.KIDKeysetID&0x0F)<<4 | 0x05 // b4b3 01, b2b1 01: CRC-32
	}
	return encodeKeyIdentifier(sp.KIDAlgo, sp.KIDMode, sp.KIDKeysetID)
}

func encodeKeyIdentifier(algo byte, mode CipherMode, keyset byte) byte {
	b := (keyset & 0x0F) << 4
	switch effectiveAlgo(algo, mode) {
	case AlgoAES:
		b |= AlgoAES // b4b3 = 00: AES-CBC (KIc) / AES-CMAC (KID)
	case AlgoDES:
		b |= AlgoDES | (byte(mode)&0x03)<<2
	default:
		b |= algo & 0x03
	}
	return b
}

// signatureLength returns the RC/CC/DS length in octets.
func (sp *SecurityProfile) signatureLength() int {
	switch sp.CertMode {
	case CertRC:
		return 4
	case CertCC:
		return ccLen
	default:
		return 0
	}
}
