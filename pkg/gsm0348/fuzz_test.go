package gsm0348

import (
	"bytes"
	"crypto/subtle"
	"encoding/binary"
	"encoding/json"
	"testing"
)

// Fuzz targets. The seeds (the pySim vectors in testdata/vectors.json and a
// few edge cases) run in every plain go test; the beta and release tiers fuzz
// each target for 5 minutes and 1 hour.

type fuzzProfile struct {
	sp       *SecurityProfile
	kic, kid []byte
}

// fuzzProfiles returns one profile per security combination of the vectors.
func fuzzProfiles(f *testing.F, fromResponses bool) ([]fuzzProfile, map[string]int) {
	vf := loadVectors(f)
	var out []fuzzProfile
	index := map[string]int{}
	add := func(s vectorSPI, kic, kid vectorKey) int {
		key := kic.Algo + kid.Algo + kic.Key + kid.Key + string(mustJSON(f, s))
		if i, ok := index[key]; ok {
			return i
		}
		index[key] = len(out)
		out = append(out, fuzzProfile{profileFromVector(f, s, kic, kid), mustDecodeHex(f, kic.Key), mustDecodeHex(f, kid.Key)})
		return len(out) - 1
	}
	if fromResponses {
		for _, v := range vf.ResponsePackets {
			i := add(v.SPI, v.KIc, v.KID)
			f.Add(byte(i), mustDecodeHex(f, v.UD))
		}
	} else {
		for _, v := range vf.CommandPackets {
			i := add(v.SPI, v.KIc, v.KID)
			f.Add(byte(i), mustDecodeHex(f, v.TAR), mustDecodeHex(f, v.Counter), mustDecodeHex(f, v.UserData))
		}
	}
	return out, index
}

// FuzzParseResponsePacket: the parser never panics, and never reports a PoR
// as authenticated unless its CC verifies (checked by refPoRCCValid, an
// independent reading of TS 31.115 4.4).
func FuzzParseResponsePacket(f *testing.F) {
	profiles, _ := fuzzProfiles(f, true)
	for _, ud := range [][]byte{
		{}, {0x02}, {0x02, 0x71, 0x00}, {0x02, 0x71, 0x00, 0xff, 0xff, 0x0a},
		{0x02, 0x71, 0x00, 0x00, 0x0b, 0x0a, 0xb0, 0x00, 0x11, 0, 0, 0, 0, 0, 0x00, 0x01},                         // unsecured error PoR
		{0x07, 0x00, 0x03, 0x01, 0x02, 0x01, 0x71, 0x00, 0x00, 0x0b, 0x0a, 0xb0, 0x00, 0x11, 0, 0, 0, 0, 0, 0, 0}, // concatenation IE first
		{0x02, 0x71, 0x00, 0x00, 0x0c, 0x0b, 0xb0, 0x00, 0x11, 0, 0, 0, 0, 1, 0, 0, 0x5a},                         // 1-octet RC/CC
	} {
		for i := range profiles {
			f.Add(byte(i), ud)
		}
	}
	f.Fuzz(func(t *testing.T, sel byte, ud []byte) {
		p := profiles[int(sel)%len(profiles)]
		r, err := p.sp.ParseResponsePacket(ud, p.kic, p.kid)
		if err != nil {
			return
		}
		if r.Authenticated {
			if p.sp.PoRCertMode != CertCC {
				t.Fatalf("authenticated without a PoR CC in the profile")
			}
			if !refPoRCCValid(p.sp, ud, p.kic, p.kid) {
				t.Fatalf("authenticated, but the CC does not verify: %x", ud)
			}
		}
		if p.sp.PoRCertMode == CertCC && !r.Authenticated &&
			(r.StatusCode < RespRCCCDSFailed || r.StatusCode > RespInsufficientSecurityLevel) {
			t.Fatalf("unauthenticated PoR accepted with status %02X", r.StatusCode)
		}
		if len(r.Data) > len(ud) {
			t.Fatalf("%d data bytes from %d input bytes", len(r.Data), len(ud))
		}
	})
}

// refPoRCCValid verifies the CC of a single-SMS PoR from TS 31.115 4.4:
// CC over UDHL IEIa IEIDLa RPL RHL TAR CNTR PCNTR RSC data+padding, then
// CNTR..padding ciphered. Written apart from parseSecured on purpose.
func refPoRCCValid(sp *SecurityProfile, ud, kic, kid []byte) bool {
	pkt := ud
	if len(ud) > 0 {
		// Strip a UDH carrying the RPI (IEI 71); the CC input always starts 02 71 00.
		if l := int(ud[0]); l >= 2 && 1+l <= len(ud) {
			for i := 1; i+1 < 1+l; i += 2 + int(ud[i+1]) {
				if ud[i] == IEIResponsePacket {
					pkt = ud[1+l:]
					break
				}
			}
		}
	}
	if len(pkt) < 6 {
		return false
	}
	rpl := int(binary.BigEndian.Uint16(pkt))
	if len(pkt) < 2+rpl || rpl < 4 {
		return false
	}
	pkt = pkt[:2+rpl]
	if pkt[2] != 10+ccLen {
		return false
	}
	rest := pkt[6:]
	if sp.PoRCiphered {
		var err error
		if rest, err = cbcDecrypt(sp.KIcAlgo, sp.KIcMode, kic, rest); err != nil {
			return false
		}
	}
	if len(rest) < 7+ccLen {
		return false
	}
	in := append([]byte{0x02, IEIResponsePacket, 0x00}, pkt[:6]...)
	in = append(in, rest[:7]...)
	in = append(in, rest[7+ccLen:]...)
	mac, err := computeMAC(sp.KIDAlgo, sp.KIDMode, kid, in)
	return err == nil && subtle.ConstantTimeCompare(mac[:ccLen], rest[7:7+ccLen]) == 1
}

// FuzzBuildCommandPacket: any TAR, counter and user data give a packet that
// decodes back (refDecodeCommand, TS 102 225 5.1 / TS 31.115 4.2) to the same
// fields with a valid RC/CC, or a length error. Never a panic.
func FuzzBuildCommandPacket(f *testing.F) {
	profiles, _ := fuzzProfiles(f, false)
	f.Add(byte(0), []byte{0, 0, 0}, []byte{0, 0, 0, 0, 0}, []byte{})
	f.Add(byte(1), []byte{0xff, 0xff, 0xff}, []byte{0xff, 0xff, 0xff, 0xff, 0xff}, bytes.Repeat([]byte{0xa5}, 300))
	f.Fuzz(func(t *testing.T, sel byte, tar, cntr, ud []byte) {
		p := profiles[int(sel)%len(profiles)]
		in := &CommandPacketInput{CipheringKey: p.kic, SigningKey: p.kid, UserData: ud}
		copy(in.TAR[:], tar)
		copy(in.Counter[:], cntr)
		pkt, err := p.sp.BuildCommandPacket(in)
		if err != nil {
			if len(ud) < 0xFFFF-64 {
				t.Fatalf("BuildCommandPacket: %v", err)
			}
			return
		}
		if msg := refDecodeCommand(p, pkt, in); msg != "" {
			t.Fatalf("%s\n packet %x", msg, pkt)
		}
	})
}

// refDecodeCommand undoes a command packet as a card would and compares it
// with the input; it returns "" when everything matches.
func refDecodeCommand(p fuzzProfile, pkt []byte, in *CommandPacketInput) string {
	sp := p.sp
	if len(pkt) < 10 || int(binary.BigEndian.Uint16(pkt)) != len(pkt)-2 {
		return "CPL does not match the length"
	}
	sigLen := signatureLength(sp.CertMode)
	if int(pkt[2]) != 13+sigLen {
		return "CHL"
	}
	if pkt[3] != sp.encodeSPI1() || pkt[4] != sp.encodeSPI2() || !bytes.Equal(pkt[7:10], in.TAR[:]) {
		return "SPI or TAR"
	}
	body := pkt[10:]
	if sp.Ciphered {
		var err error
		if body, err = cbcDecrypt(sp.KIcAlgo, sp.KIcMode, p.kic, body); err != nil {
			return "decipher: " + err.Error()
		}
	}
	if len(body) < 6+sigLen || !bytes.Equal(body[:5], in.Counter[:]) {
		return "CNTR"
	}
	pcntr := int(body[5])
	sig, data := body[6:6+sigLen], body[6+sigLen:]
	if pcntr > len(data) || !bytes.Equal(data[:len(data)-pcntr], in.UserData) {
		return "user data or PCNTR"
	}
	signed := append(append(append([]byte{}, pkt[:10]...), body[:6]...), data...)
	switch sp.CertMode {
	case CertCC:
		mac, err := computeMAC(sp.KIDAlgo, sp.KIDMode, p.kid, signed)
		if err != nil || !bytes.Equal(mac[:ccLen], sig) {
			return "CC"
		}
	case CertRC:
		if !bytes.Equal(computeRC(signed), sig) {
			return "RC"
		}
	}
	return ""
}

// FuzzSplitResponseUD: never panics; the header and packet are the input.
func FuzzSplitResponseUD(f *testing.F) {
	f.Add([]byte{0x02, 0x71, 0x00, 0x00, 0x0b})
	f.Add([]byte{0x07, 0x00, 0x03, 0x0a, 0x02, 0x01, 0x71, 0x00, 0x00})
	f.Add([]byte{0xff, 0x71})
	f.Fuzz(func(t *testing.T, ud []byte) {
		udh, pkt := SplitResponseUD(ud)
		if !bytes.Equal(append(append([]byte{}, udh...), pkt...), ud) {
			t.Fatalf("split %x into %x + %x", ud, udh, pkt)
		}
	})
}

func mustJSON(t testing.TB, v any) []byte {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
