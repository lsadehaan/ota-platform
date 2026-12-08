package gsm0348

import (
	"bytes"
	"encoding/hex"
	"testing"
)

// Lab test keys of the onomondo-uicc default card (TAR B00011, keyset 3).
var (
	labKIc = "00112233445566778899aabbccddeeff"
	labKID = "0123456789abcdef0123456701234567"
)

func labAESProfile() *SecurityProfile {
	return &SecurityProfile{
		CertMode: CertCC, Ciphered: true, CounterMode: CounterReplayCheck,
		PoRMode: PoRAlways, PoRCertMode: CertCC, PoRCiphered: true, PoRProtocol: PoRViaDeliverReport,
		KIcAlgo: AlgoAES, KIcKeysetID: 3, KIDAlgo: AlgoAES, KIDKeysetID: 3,
	}
}

// A PoR returned by onomondo-uicc (via pySim-smpp2sim) for the compact script
// SELECT 6F7B / READ BINARY 3 bytes, ciphered and with CC.
func TestParseResponsePacket_OnomondoUICC(t *testing.T) {
	ud := mustDecodeHex(t, "027100002412b00011bb465a25cb458cf7fcc7c9f71d4f8907973c2c0756df18b48aa83b12be442863")
	r, err := labAESProfile().ParseResponsePacket(ud, mustDecodeHex(t, labKIc), mustDecodeHex(t, labKID))
	if err != nil {
		t.Fatal(err)
	}
	if !r.Authenticated {
		t.Error("not authenticated")
	}
	if r.TAR != [3]byte{0xB0, 0x00, 0x11} || r.Counter != [5]byte{0, 0, 0, 0, 1} || r.PCNTR != 11 || r.StatusCode != RespOK {
		t.Errorf("header: TAR %x CNTR %x PCNTR %d RSC %02X", r.TAR, r.Counter, r.PCNTR, r.StatusCode)
	}
	if hex.EncodeToString(r.Data) != "029000ffffff" {
		t.Errorf("data %x", r.Data)
	}
	if r.Remote == nil || r.Remote.Executed != 2 || r.Remote.LastSW != 0x9000 || !bytes.Equal(r.Remote.LastData, []byte{0xff, 0xff, 0xff}) || !r.Remote.Success() {
		t.Errorf("remote %+v", r.Remote)
	}
}

func TestParseResponsePacket_WrongKeyOrTamper(t *testing.T) {
	ud := mustDecodeHex(t, "027100002412b00011bb465a25cb458cf7fcc7c9f71d4f8907973c2c0756df18b48aa83b12be442863")
	if _, err := labAESProfile().ParseResponsePacket(ud, mustDecodeHex(t, labKIc), make([]byte, 16)); err == nil {
		t.Error("wrong KID accepted")
	}
	bad := append([]byte(nil), ud...)
	bad[len(bad)-1] ^= 0x01
	if _, err := labAESProfile().ParseResponsePacket(bad, mustDecodeHex(t, labKIc), mustDecodeHex(t, labKID)); err == nil {
		t.Error("tampered PoR accepted")
	}
}

// Unsecured PoR examples from pySim's ota.py.
func TestParseResponsePacket_Plain(t *testing.T) {
	sp := &SecurityProfile{PoRMode: PoRAlways}
	r, err := sp.ParseResponsePacket(mustDecodeHex(t, "027100000e0ab000110000000000000001612f"), nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if r.Authenticated || r.StatusCode != RespOK || r.Remote == nil || r.Remote.Executed != 1 || r.Remote.LastSW != 0x612f {
		t.Errorf("got %+v remote %+v", r, r.Remote)
	}
	// Same packet without the UDH (already stripped upstream).
	if r2, err := sp.ParseResponsePacket(mustDecodeHex(t, "000e0ab000110000000000000001612f"), nil, nil); err != nil || r2.Remote == nil || r2.Remote.LastSW != 0x612f {
		t.Errorf("no-UDH parse: %v %+v", err, r2)
	}
}

// A card that rejects a command may answer with an unsecured error PoR even
// when the profile asks for a secured one.
func TestParseResponsePacket_UnsecuredErrorPoR(t *testing.T) {
	ud := mustDecodeHex(t, "027100000b0ab00011000000000100"+"01")
	r, err := labAESProfile().ParseResponsePacket(ud, mustDecodeHex(t, labKIc), mustDecodeHex(t, labKID))
	if err != nil {
		t.Fatal(err)
	}
	if r.Authenticated || r.StatusCode != RespRCCCDSFailed {
		t.Errorf("got authenticated=%v status=%02X", r.Authenticated, r.StatusCode)
	}
}

func TestSplitResponseUD(t *testing.T) {
	udh, pkt := SplitResponseUD(mustDecodeHex(t, "0500030a0201027100"+"000b"))
	// concatenation IE (00 03 0a 02 01) without IEI 71 in a 5-byte UDH: not a response UDH
	if udh != nil || len(pkt) != 11 {
		t.Errorf("udh %x pkt %x", udh, pkt)
	}
	udh, pkt = SplitResponseUD(mustDecodeHex(t, "070003"+"0a0201"+"7100"+"000b"))
	if hex.EncodeToString(udh) != "0700030a02017100" || hex.EncodeToString(pkt) != "000b" {
		t.Errorf("udh %x pkt %x", udh, pkt)
	}
}
