package controlplane_test

import (
	"encoding/hex"
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"

	"ota-platform/internal/keystore"
)

func exampleDraft(t *testing.T, name string) map[string]any {
	t.Helper()
	src, err := os.ReadFile("../derive/examples/" + name + ".js")
	if err != nil {
		t.Fatal(err)
	}
	vec, err := os.ReadFile("../derive/examples/" + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	return map[string]any{"name": name, "source": string(src), "vectors": json.RawMessage(vec)}
}

// An admin adds a method and a master key and sets a card to them.
func TestDerivationAPI(t *testing.T) {
	e := newSCP81Env(t)
	draft := exampleDraft(t, "label-tlv-cmac")

	res := e.must(200, "POST", "/api/v1/derivation-methods/dry-run", draft).list()
	if len(res) != 5 || res[0].(map[string]any)["ok"] != true {
		t.Fatalf("dry run %v", res)
	}
	m := e.must(201, "POST", "/api/v1/derivation-methods", draft).data()
	id := m["id"].(string)
	if m["active_version"] != nil {
		t.Fatalf("active without a test: %v", m)
	}
	// Not usable before it is active.
	f := e.fixture("derived", 1)
	key := strings.Repeat("5a", 15) + "01"
	master := map[string]any{"label": "OP-1", "algorithm": "aes", "value": key, "kcv": "000000"}
	if r := e.admin("POST", "/api/v1/master-keys", master); r.Status != 422 || strings.Contains(string(r.Raw), key) {
		t.Fatalf("wrong KCV: %d %s", r.Status, r.Raw)
	}
	master["kcv"] = masterKCV(t, key)
	info := e.must(201, "POST", "/api/v1/master-keys", master)
	if strings.Contains(string(info.Raw), key) || info.data()["provider"] != "software" {
		t.Fatalf("%s", info.Raw)
	}
	var iccid string
	if err := e.db.Raw(`SELECT iccid FROM cards WHERE id = ?`, f.cardIDs[0]).Scan(&iccid).Error; err != nil {
		t.Fatal(err)
	}
	number := iccid
	if len(number)%2 == 1 {
		number += "f"
	}
	identity := "8004" + hex.EncodeToString([]byte("OP-1")) + "81" + hex.EncodeToString([]byte{byte(len(number) / 2)}) + number
	card := map[string]any{"sd_aid": "a000000151000000", "identity_format": "opaque", "opaque_identity": identity, "kvn": 64,
		"psk_source": "derived", "psk_method": "label-tlv-cmac", "psk_master_keys": []string{"OP-1"}}
	path := "/api/v1/cards/" + f.cardIDs[0] + "/scp81"
	if r := e.admin("PUT", path, card); r.Status != 422 || !strings.Contains(r.errText(), "no active version") {
		t.Fatalf("method not active: %d %s", r.Status, r.Raw)
	}

	// A version that fails its vectors does not become active.
	bad := exampleDraft(t, "label-tlv-cmac")
	bad["source"] = strings.Replace(bad["source"].(string), `fromText("PSK")`, `fromText("KEY")`, 1)
	e.must(201, "POST", "/api/v1/derivation-methods/"+id+"/versions", bad)
	if r := e.admin("POST", "/api/v1/derivation-methods/"+id+"/versions/2/activate", nil); r.Status != 422 || r.Body["details"] == nil {
		t.Fatalf("failing version: %d %s", r.Status, r.Raw)
	}
	a := e.must(200, "POST", "/api/v1/derivation-methods/"+id+"/versions/1/activate", nil).data()
	if a["method"].(map[string]any)["active_version"] != float64(1) {
		t.Fatalf("%v", a)
	}
	if v := e.must(200, "PUT", path, card).data(); v["psk_method"] != "label-tlv-cmac" || v["psk_master_keys"].([]any)[0] != "OP-1" {
		t.Fatalf("%v", v)
	}
	if c := e.must(200, "POST", path+"/check-psk", nil).list(); len(c) != 1 || c[0].(map[string]any)["ok"] != true || len(c[0].(map[string]any)["kcv"].(string)) != 6 {
		t.Fatalf("check %v", c)
	}
	if ms := e.must(200, "GET", "/api/v1/scp81", nil).data()["psk_methods"].([]any); len(ms) != 1 || ms[0] != "label-tlv-cmac" {
		t.Fatalf("%v", ms)
	}
	// In use: neither can be deleted.
	if r := e.admin("DELETE", "/api/v1/derivation-methods/"+id, nil); r.Status != http.StatusConflict {
		t.Fatalf("%d %s", r.Status, r.Raw)
	}
	if r := e.admin("DELETE", "/api/v1/master-keys/OP-1", nil); r.Status != http.StatusConflict {
		t.Fatalf("%d %s", r.Status, r.Raw)
	}
	vs := e.must(200, "GET", "/api/v1/derivation-methods/"+id+"/versions", nil).list()
	if len(vs) != 2 || vs[1].(map[string]any)["active"] != true || vs[0].(map[string]any)["source"] != nil {
		t.Fatalf("%v", vs)
	}
	if v := e.must(200, "GET", "/api/v1/derivation-methods/"+id+"/versions/1", nil).data(); v["source"] != draft["source"] {
		t.Fatal("source differs")
	}
	if ks := e.must(200, "GET", "/api/v1/master-keys", nil); strings.Contains(string(ks.Raw), key) || len(ks.list()) != 1 {
		t.Fatalf("%s", ks.Raw)
	}
	// Back to a stored PSK: both can go.
	e.must(200, "PUT", path, map[string]any{"sd_aid": "a000000151000000", "identity_format": "opaque", "opaque_identity": identity, "kvn": 64})
	e.must(200, "DELETE", "/api/v1/derivation-methods/"+id, nil)
	e.must(200, "DELETE", "/api/v1/master-keys/OP-1", nil)

	// Admins only, and every step is in the audit trail without the key.
	for role, want := range map[string]int{"viewer": 403, "operator": 403, "key_custodian": 403, "admin": 200} {
		k := e.must(201, "POST", "/api/v1/keys", map[string]any{"name": "d-" + role, "role": role}).data()["key"].(string)
		for _, p := range []string{"/api/v1/derivation-methods", "/api/v1/master-keys"} {
			if r := e.request("GET", p, k, nil); r.Status != want {
				t.Errorf("%s %s: %d", role, p, r.Status)
			}
		}
	}
	var actions []string
	if err := e.db.Raw(`SELECT action || ' ' || outcome FROM audit_events WHERE (action LIKE 'derivation_method.%' OR action LIKE 'master_key.%')
		AND (object_id IN (?, 'OP-1') OR object_id = '') ORDER BY id`, id).Scan(&actions).Error; err != nil {
		t.Fatal(err)
	}
	got := strings.Join(actions, ", ")
	for _, want := range []string{"derivation_method.create ok", "derivation_method.add_version ok", "derivation_method.activate failed", "derivation_method.activate ok",
		"master_key.create failed", "master_key.create ok", "master_key.delete failed", "master_key.delete ok", "derivation_method.delete ok"} {
		if !strings.Contains(got, want) {
			t.Errorf("audit trail lacks %s: %s", want, got)
		}
	}
	if n := e.count(`SELECT count(*) FROM audit_events WHERE summary LIKE ? OR details::text LIKE ?`, "%"+key+"%", "%"+key+"%"); n != 0 {
		t.Error("the audit trail holds the key")
	}
}

func masterKCV(t *testing.T, key string) string {
	t.Helper()
	b, err := hex.DecodeString(key)
	if err != nil {
		t.Fatal(err)
	}
	kcv, err := keystore.KCV(keystore.KCVAESZero, b)
	if err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(kcv)
}
