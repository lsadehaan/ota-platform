package globalplatform

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"

	"ota-platform/pkg/expanded"
)

// TestPutKeyG7Golden builds the golden G7 PUT KEY commands (SGP.11 Annex E
// PUTKEY_SCP81 and the lab rotation, testdata/scp81/g7_putkey.json) and their
// expanded-format scripts byte for byte.
func TestPutKeyG7Golden(t *testing.T) {
	raw, err := os.ReadFile("../../testdata/scp81/g7_putkey.json")
	if err != nil {
		t.Fatal(err)
	}
	var f struct {
		Vectors []struct {
			Name, KVN, PSK, DEK, APDU string
			PSKKID                    string `json:"psk_kid"`
			EncryptionKey             string `json:"encryption_key"`
			ExpandedDefinite          string `json:"expanded_definite"`
			ExpandedIndefinite        string `json:"expanded_indefinite"`
		} `json:"vectors"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Vectors) == 0 {
		t.Fatal("no G7 vectors")
	}
	h := func(s string) []byte {
		b, err := hex.DecodeString(s)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	for _, v := range f.Vectors {
		t.Run(v.Name, func(t *testing.T) {
			apdu, err := BuildPutKey(&PutKeyRequest{NewKVN: h(v.KVN)[0], FirstKID: h(v.PSKKID)[0], DEK: h(v.EncryptionKey),
				Keys: []PutKeyComponent{{Type: KeyTypePSKTLS, Value: h(v.PSK)}, {Type: KeyTypeAES, Value: h(v.DEK)}}})
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(apdu, h(v.APDU)) {
				t.Fatalf("PUT KEY\n got %X\nwant %s", apdu, v.APDU)
			}
			for _, c := range []struct {
				coding expanded.Coding
				want   string
			}{{expanded.Definite, v.ExpandedDefinite}, {expanded.Indefinite, v.ExpandedIndefinite}} {
				got, err := expanded.EncodeAPDUs(c.coding, apdu)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(got, h(c.want)) {
					t.Errorf("%s script\n got %X\nwant %s", c.coding, got, c.want)
				}
			}
		})
	}
}
