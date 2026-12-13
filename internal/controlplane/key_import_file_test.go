package controlplane_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestKeyFileImport(t *testing.T) {
	e := newEnv(t)
	e.fixture("kf", 2)
	before := e.count("SELECT COALESCE(max(id), 0) FROM audit_events")
	kic, kid, kik := strings.Repeat("a1", 16), strings.Repeat("b2", 16), strings.Repeat("c3", 16)
	var file strings.Builder
	file.WriteString("ICCID;KVN;ALG;KIC;KID;KIK\n")
	for i := range 2 {
		fmt.Fprintf(&file, "%s;5;aes;%s;%s;%s\n", fmt.Sprintf("89882%014d", 2000+i), kic, kid, kik)
	}
	custodian := e.must(201, "POST", "/api/v1/keys", map[string]any{"name": "kc", "role": "key_custodian"}).data()["key"].(string)
	operator := e.must(201, "POST", "/api/v1/keys", map[string]any{"name": "op", "role": "operator"}).data()["key"].(string)

	if r := e.upload("/api/v1/key-imports/file", operator, "vendor.csv", file.String()); r.Status != http.StatusForbidden {
		t.Fatalf("operator: %d", r.Status)
	}

	// Dry run: checked, nothing stored.
	r := e.uploadForm("/api/v1/key-imports/file", custodian, "vendor.csv", file.String(), map[string]string{"dry_run": "true"})
	if r.Status != http.StatusOK {
		t.Fatalf("dry run: %d %s", r.Status, r.Raw)
	}
	if n := e.count("SELECT count(*) FROM card_keys WHERE kvn = 5"); n != 0 {
		t.Fatalf("dry run stored %d keys", n)
	}

	r = e.upload("/api/v1/key-imports/file", custodian, "vendor.csv", file.String())
	if r.Status != http.StatusCreated {
		t.Fatalf("import: %d %s", r.Status, r.Raw)
	}
	for _, v := range []string{kic, kid, kik, strings.ToUpper(kic)} {
		if strings.Contains(string(r.Raw), v) {
			t.Fatal("the response carries a key value")
		}
	}
	d := r.data()
	f := d["file"].(map[string]any)
	if f["cards"] != float64(2) || f["keys"] != float64(6) || d["result"].(map[string]any)["inserted"] != float64(6) {
		t.Fatalf("import result: %s", r.Raw)
	}
	if n := e.count("SELECT count(*) FROM card_keys WHERE kvn = 5 AND algorithm = 'aes'"); n != 6 {
		t.Fatalf("stored keys: %d", n)
	}

	// Again in insert-only: rejected by line, nothing changed.
	r = e.upload("/api/v1/key-imports/file", custodian, "vendor.csv", file.String())
	if r.Status != http.StatusUnprocessableEntity {
		t.Fatalf("second import: %d", r.Status)
	}

	// A file with an unknown card and no algorithm.
	r = e.upload("/api/v1/key-imports/file", custodian, "bad.csv", "ICCID;KVN;KIC;KID\n8988200000000099991;6;"+kic+";"+kid+"\n")
	if r.Status != http.StatusUnprocessableEntity || !strings.Contains(string(r.Raw), "algorithm") {
		t.Fatalf("no algorithm: %d %s", r.Status, r.Raw)
	}

	var audit []struct{ Summary, Outcome string }
	// The audit trail is append-only, so earlier tests' events stay: take this test's.
	e.db.Raw("SELECT summary, outcome FROM audit_events WHERE action = 'key.import' AND id > ? ORDER BY id", before).Scan(&audit)
	if len(audit) != 5 || audit[0].Outcome != "denied" || audit[2].Outcome != "ok" || !strings.Contains(audit[2].Summary, "Loaded key file vendor.csv: 2 cards, 6 keys") {
		t.Fatalf("audit: %+v", audit)
	}
	for _, a := range audit {
		if strings.Contains(a.Summary, kic) {
			t.Fatal("audit carries a key value")
		}
	}
}
