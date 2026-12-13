package controlplane_test

import (
	"crypto/aes"
	"encoding/hex"
	"net/http"
	"strings"
	"testing"
)

func aesZeroKCV(t *testing.T, key string) string {
	t.Helper()
	k, _ := hex.DecodeString(key)
	b, err := aes.NewCipher(k)
	if err != nil {
		t.Fatal(err)
	}
	out := make([]byte, 16)
	b.Encrypt(out, make([]byte, 16))
	return hex.EncodeToString(out[:3])
}

func TestKeyImportAPI(t *testing.T) {
	e := newEnv(t)
	f := e.fixture("keys", 2)
	card0 := e.must(200, "GET", "/api/v1/cards/"+f.cardIDs[0], nil).data()
	card1 := e.must(200, "GET", "/api/v1/cards/"+f.cardIDs[1], nil).data()

	// Card create put KIc/KID in key set 3 (the profile's application).
	keys := e.must(200, "GET", "/api/v1/cards/"+f.cardIDs[0]+"/keys", nil).list()
	if len(keys) != 2 || keys[0].(map[string]any)["kvn"].(float64) != 3 || keys[0].(map[string]any)["type"] != "scp80_kic" {
		t.Fatalf("keys after create: %v", keys)
	}

	kicA, kidA := strings.Repeat("a1", 16), strings.Repeat("b2", 16)
	psk := strings.Repeat("5c", 16)
	body := map[string]any{
		"source": "vendor-order-7.out", "mode": "insert-only", "verify_kcv": true,
		"cards": []any{
			map[string]any{"iccid": card0["iccid"], "line": 4, "keysets": []any{
				map[string]any{"kvn": 2, "keys": []any{
					map[string]any{"kid": 1, "type": "scp80_kic", "algorithm": "aes", "value": kicA, "kcv": aesZeroKCV(t, kicA)},
					map[string]any{"kid": 2, "type": "scp80_kid", "algorithm": "aes", "value": kidA, "kcv": "000000", "line": 5},
				}},
				map[string]any{"kvn": 0x40, "keys": []any{
					map[string]any{"kid": 1, "type": "scp81_psk", "value": psk},
				}},
			}},
			map[string]any{"iccid": "8988200000000000999", "line": 9, "keysets": []any{
				map[string]any{"kvn": 2, "keys": []any{map[string]any{"kid": 1, "type": "scp80_kic", "algorithm": "aes", "value": kicA, "kcv": aesZeroKCV(t, kicA)}}},
			}},
		},
	}
	r := e.admin("POST", "/api/v1/key-imports", body)
	if r.Status != http.StatusUnprocessableEntity || r.Body["error_count"].(float64) != 3 {
		t.Fatalf("rejection: %d %s", r.Status, r.Raw)
	}
	lines := map[float64]string{}
	for _, d := range r.Body["details"].([]any) {
		m := d.(map[string]any)
		lines[m["line"].(float64)] = m["message"].(string)
	}
	if lines[5] != "KCV mismatch" || !strings.Contains(lines[4], "KCV missing") || lines[9] != "no card with this ICCID" {
		t.Fatalf("details: %v", lines)
	}
	for _, secret := range []string{kicA, kidA, psk} {
		if strings.Contains(strings.ToLower(string(r.Raw)), secret) {
			t.Fatal("key material in the error response")
		}
	}
	if n := e.count(`SELECT count(*) FROM card_keys WHERE card_id = ? AND kvn IN (2, 64)`, f.cardIDs[0]); n != 0 {
		t.Fatalf("%d keys written by a rejected import", n)
	}

	// Fixed: the PSK gets its KCV, the bad line and unknown card go.
	cards := body["cards"].([]any)[:1]
	ks := cards[0].(map[string]any)["keysets"].([]any)
	ks[0].(map[string]any)["keys"].([]any)[1].(map[string]any)["kcv"] = aesZeroKCV(t, kidA)
	body["cards"] = cards
	body["verify_kcv"] = false
	delete(ks[1].(map[string]any)["keys"].([]any)[0].(map[string]any), "kcv")
	body["dry_run"] = true
	dry := e.must(200, "POST", "/api/v1/key-imports", body).data()
	if dry["dry_run"] != true || dry["inserted"].(float64) != 3 || dry["batch_id"] != nil {
		t.Fatalf("dry run: %v", dry)
	}
	body["dry_run"] = false
	opKey := e.must(201, "POST", "/api/v1/keys", map[string]any{"name": "ops", "role": "operator"}).data()["key"].(string)
	if r := e.request("POST", "/api/v1/key-imports", opKey, body); r.Status != http.StatusForbidden {
		t.Fatalf("operate key may import keys: %d", r.Status)
	}
	done := e.must(201, "POST", "/api/v1/key-imports", body).data()
	if done["inserted"].(float64) != 3 || done["batch_id"] == "" || done["results"].([]any)[0].(map[string]any)["status"] != "inserted" {
		t.Fatalf("import: %v", done)
	}
	keys = e.must(200, "GET", "/api/v1/cards/"+f.cardIDs[0]+"/keys", nil).list()
	if len(keys) != 5 {
		t.Fatalf("keys: %v", keys)
	}
	for _, k := range keys {
		m := k.(map[string]any)
		if _, ok := m["value"]; ok {
			t.Fatal("key value listed")
		}
		if m["kvn"].(float64) == 2 && (m["source_file"] != "vendor-order-7.out" || m["kcv_source"] != "received" || m["import_batch_id"] != done["batch_id"]) {
			t.Fatalf("provenance: %v", m)
		}
	}
	batches := e.must(200, "GET", "/api/v1/key-imports", nil).list()
	if len(batches) != 1 || batches[0].(map[string]any)["created_by"] != "key:bootstrap" {
		t.Fatalf("batches: %v", batches)
	}
	_ = card1
}
