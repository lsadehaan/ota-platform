package smsframe

import (
	"bytes"
	"encoding/hex"
	"testing"
)

func TestParseDeliverReportAckWithPoR(t *testing.T) {
	// RP-ACK report from the lab handset: UDHI, PI 07, PID 7F, DCS F6,
	// UDL 0x0b, UD = UDH 02 71 00 + 8 octets.
	tpdu, _ := hex.DecodeString("40077ff60b027100000b0aB000110000")
	r, err := ParseDeliverReport(tpdu, false)
	if err != nil {
		t.Fatal(err)
	}
	if r.Error || !r.UDHI || r.PID == nil || *r.PID != 0x7f || r.DCS == nil || *r.DCS != 0xf6 {
		t.Fatalf("header: %+v", r)
	}
	if want, _ := hex.DecodeString("027100000b0ab000110000"); !bytes.Equal(r.UD, want) {
		t.Fatalf("UD %x", r.UD)
	}
}

func TestParseDeliverReportError(t *testing.T) {
	tpdu, _ := hex.DecodeString("00d500")
	r, err := ParseDeliverReport(tpdu, true)
	if err != nil {
		t.Fatal(err)
	}
	if !r.Error || r.FCS != 0xd5 || r.UD != nil {
		t.Fatalf("%+v", r)
	}
	if FCSText(r.FCS) != "SIM data download error" {
		t.Fatal(FCSText(r.FCS))
	}
}

func TestParseDeliverReportErrorWithUD(t *testing.T) {
	tpdu, _ := hex.DecodeString("40d4077ff603027100")
	r, err := ParseDeliverReport(tpdu, true)
	if err != nil {
		t.Fatal(err)
	}
	if r.FCS != 0xd4 || !bytes.Equal(r.UD, []byte{0x02, 0x71, 0x00}) {
		t.Fatalf("%+v %x", r, r.UD)
	}
}

func TestParseDeliverReportBad(t *testing.T) {
	for _, s := range []string{"", "01", "40077ff6ff0271"} {
		b, _ := hex.DecodeString(s)
		if _, err := ParseDeliverReport(b, false); err == nil {
			t.Fatalf("%q accepted", s)
		}
	}
}
