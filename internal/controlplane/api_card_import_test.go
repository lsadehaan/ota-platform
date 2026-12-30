package controlplane_test

import (
	"fmt"
	"net/http"
	"strings"
	"testing"
)

// The card import reads files with the key file parser: columns by name, in
// any order and with any of its separators, with the same checks.
func TestCardImportFile(t *testing.T) {
	e := newEnv(t)
	const profile = "card-import"
	e.fixture(profile, 1)
	k := func(b string) string { return strings.Repeat(b, 16) }
	line := func(n int, imsi, prof, kvn, kic, kid, kek, alg string) string {
		return fmt.Sprintf("%s;%s;%s;8999888%011d;3199%07d;%s;%s;%s\n", kic, kid, imsi, n, n, prof, kvn, kek+";"+alg)
	}
	file := "KIC;KID;IMSI;ICCID;MSISDN;Profile Name;KVN;KEK;ALG\n" +
		line(1, "001010000009001", profile, "", k("a1"), k("b1"), "", "") + // line 2: key set 1
		line(2, "001010000009001", profile, "3", k("a2"), k("b2"), k("c2"), "aes") + // the same IMSI, key set 3 with a KIK
		line(3, "001010000009003", profile, "16", k("a3"), k("b3"), "", "") + // 4: not an OTA key set
		line(4, "001010000009004", profile, "", k("a4"), k("b4"), "", "3des") + // 5: not the profile's algorithm
		line(5, "001010000009005", profile, "1", k("a5"), k("b5"), "", "") + // 6, 7: two key sets
		line(5, "001010000009005", profile, "2", k("a6"), k("b6"), "", "") +
		line(6, "", profile, "", k("a7"), k("b7"), "", "") + // 8
		line(7, "001010000009007", "", "", k("a8"), k("b8"), "", "") + // 9
		line(8, "001010000009008", profile, "", k("a9"), "", "", "") + // 10
		line(9, "001010000009009", profile, "", "xyz", k("ba"), "", "") + // 11
		"only;three;values\n" // 12
	for _, dry := range []string{"true", "false"} {
		r := e.uploadForm("/api/v1/cards/import", bootstrapKey, "cards.csv", file, map[string]string{"dry_run": dry})
		d := r.data()
		if r.Status != http.StatusOK || d["cards"].(float64) != 10 || d["created"].(float64) != 2 || d["skipped"].(float64) != 0 || d["errors"].(float64) != 8 {
			t.Fatalf("dry_run %s: %d %s", dry, r.Status, r.Raw)
		}
		var details []string
		for _, s := range d["details"].([]any) {
			details = append(details, s.(string))
		}
		got := strings.Join(details, "\n")
		for _, want := range []string{"line 4: kvn must be", "line 5: kic: the file says des", "line 6: key sets 1 and 2", "line 8: imsi: missing",
			"line 9: profile_name: missing", "line 10: kid: missing", "line 11: KIC: ", "line 12: 3 values"} {
			if !strings.Contains(got, want) {
				t.Errorf("no %q in:\n%s", want, got)
			}
		}
		want := int64(0)
		if dry == "false" {
			want = 2
		}
		if n := e.count("SELECT count(*) FROM cards WHERE iccid LIKE '8999888%'"); n != want {
			t.Fatalf("dry_run %s: %d cards stored, want %d", dry, n, want)
		}
	}
	if n := e.count(`SELECT count(*) FROM card_keys k JOIN cards c ON c.id = k.card_id
		WHERE c.iccid = '899988800000000002' AND c.kvn = 3 AND k.kvn = 3 AND k.algorithm = 'aes' AND k.key_type IN ('scp80_kic', 'scp80_kid', 'scp80_kik')`); n != 3 {
		t.Fatalf("%d keys of the card with key set 3, want 3", n)
	}

	for want, csv := range map[string]string{
		"missing profile_name, kid": "iccid,imsi,msisdn,kic\n",
		"could not be read":         "a,b,c\n1,2,3\n",
		"maps to kic:1":             "iccid,imsi,msisdn,profile_name,kic1,kid,KIC_1\n",
	} {
		if r := e.upload("/api/v1/cards/import", bootstrapKey, "cards.csv", csv); r.Status != http.StatusUnprocessableEntity || !strings.Contains(string(r.Raw), want) {
			t.Errorf("want 422 with %q: %d %s", want, r.Status, r.Raw)
		}
	}
}

// More warnings than are listed do not reject a file (ICCIDs without a check
// digit warn on every line).
func TestCardImportManyWarnings(t *testing.T) {
	e := newEnv(t)
	const profile = "card-import"
	e.fixture(profile, 1)
	const n = 6000 // more than a batch, too
	var b strings.Builder
	b.WriteString("iccid,imsi,msisdn,profile_name,kic,kid\n")
	for i := range n {
		fmt.Fprintf(&b, "8999777%011d,00101%010d,3177%07d,%s,%032x,%032x\n", i, i, i, profile, i, i+1)
	}
	d := e.upload("/api/v1/cards/import", bootstrapKey, "cards.csv", b.String()).data()
	if d["created"].(float64) != n || d["errors"].(float64) != 0 || len(d["warnings"].([]any)) == 0 {
		t.Fatalf("created %v errors %v", d["created"], d["errors"])
	}
}
