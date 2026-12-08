package scp81

import (
	"bytes"
	"testing"
)

// FuzzParseTrigger: the trigger parser takes card-side test data and
// vectors; it must not panic, and what it accepts must re-parse.
func FuzzParseTrigger(f *testing.F) {
	t := &Trigger{Security: &Security{Identity: []byte("id"), KVN: 0x40, KID: 1}, HTTP: &HTTPPost{URI: "/scp81/admin", Host: "ras.lab"}}
	if b, err := t.Encode(); err == nil {
		f.Add(b)
	}
	f.Add([]byte{0x81, 0x00})
	f.Fuzz(func(t *testing.T, b []byte) {
		pt, err := ParseTrigger(b)
		if err != nil || pt == nil {
			return
		}
		if _, err := ParseTrigger(b); err != nil {
			t.Fatalf("second parse: %v", err)
		}
	})
}

// FuzzSGP02Identity: identities come from the card's ClientKeyExchange.
// A parsed SGP.02 identity re-encodes to the same lookup key, in either hex
// case; anything else is opaque and keyed by its exact bytes.
func FuzzSGP02Identity(f *testing.F) {
	id := SGP02Identity{SDAID: []byte{0xA0, 0, 0, 1, 0x51, 0, 0, 0}, KID: 1, KVN: 0x40}
	f.Add([]byte(id.String()))
	f.Add([]byte("card-1"))
	f.Fuzz(func(t *testing.T, raw []byte) {
		key, format := LookupKey(raw)
		p, ok := ParseSGP02Identity(raw)
		if !ok {
			if format != IdentityFormatOpaque || !bytes.Equal(key, append([]byte(IdentityFormatOpaque+":"), raw...)) {
				t.Fatalf("opaque key %q %s", key, format)
			}
			return
		}
		again, ok := ParseSGP02Identity([]byte(p.String()))
		if !ok || again.KVN != p.KVN || again.KID != p.KID || !bytes.Equal(again.SDAID, p.SDAID) || again.EID != p.EID {
			t.Fatalf("round trip %+v %+v", p, again)
		}
		k2, _ := LookupKey(bytes.ToLower(raw))
		if !bytes.Equal(key, k2) {
			t.Fatal("SGP.02 lookup key depends on hex case")
		}
	})
}
