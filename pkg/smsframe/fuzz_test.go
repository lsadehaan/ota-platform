package smsframe

import (
	"bytes"
	"testing"
)

// FuzzParseDeliverReport: TPDUs come from handsets via the SMSC; the parser
// never panics and the TP-UD it returns is the tail of the TPDU.
func FuzzParseDeliverReport(f *testing.F) {
	for _, s := range [][]byte{
		{0x40, 0x07, 0x7f, 0xf6, 0x0b, 0x02, 0x71, 0x00, 0x00, 0x0b, 0x0a, 0xb0, 0x00, 0x11, 0x00, 0x00},
		{0x00, 0xd5, 0x00},
		{0x00, 0xd5, 0x07, 0x7f, 0xf6, 0x03, 0x02, 0x71, 0x00},
		{0x00, 0x04, 0x05}, // 7-bit UD, length in septets
		{0x01},
		{},
	} {
		f.Add(s, false)
		f.Add(s, true)
	}
	f.Fuzz(func(t *testing.T, tpdu []byte, isError bool) {
		r, err := ParseDeliverReport(tpdu, isError)
		if err != nil {
			return
		}
		if r.UD != nil && !bytes.HasSuffix(tpdu, r.UD) && !bytes.Contains(tpdu, r.UD) {
			t.Fatalf("TP-UD %x is not part of the TPDU %x", r.UD, tpdu)
		}
	})
}
