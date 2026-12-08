package persofile

import (
	"encoding/json"
	"strings"
	"testing"
)

// Findings of the first review (docs/reviews/persofile-codex-1.md).
func TestReviewFindings(t *testing.T) {
	// 1: a row's KVN must not let two columns fill the same key.
	csv := "ICCID,KVN,KIC,KIC2\n" +
		"8999901000000009998,2,2b7e151628aed2a6abf7158809cf4f3c,000102030405060708090a0b0c0d0e0f\n"
	f, err := Parse(strings.NewReader(csv), Options{})
	if err != nil || f.OK() {
		t.Errorf("KVN 2 with KIC and KIC2 accepted")
	}
	// 1b: KIC (version from the row) and KIC1 are distinct in a KVN 2 row.
	csv = "ICCID,KVN,KIC,KIC1\n" +
		"8999901000000009998,2,2b7e151628aed2a6abf7158809cf4f3c,000102030405060708090a0b0c0d0e0f\n"
	if f, err := Parse(strings.NewReader(csv), Options{}); err != nil || !f.OK() || len(f.Records[0].KeySets) != 2 {
		t.Errorf("KVN 2 with KIC and KIC1 refused")
	}
	// 1c: so are their check value columns.
	csv = "ICCID,KVN,KIC,KIC1,KIC_KCV,KIC1_KCV\n8999901000000009998,2,2b7e151628aed2a6abf7158809cf4f3c,000102030405060708090a0b0c0d0e0f,,\n"
	if f, err := Parse(strings.NewReader(csv), Options{}); err != nil || !f.OK() {
		t.Errorf("KIC_KCV and KIC1_KCV refused")
	}
	// 2: a declared key length must fit the algorithm.
	csv = "ICCID,KVN,ALG,KEYLEN,KIC\n8999901000000009998,1,aes,8,0011223344556677\n"
	if f, err := Parse(strings.NewReader(csv), Options{}); err != nil || f.OK() {
		t.Errorf("AES with an 8-byte key accepted")
	}
	// 3: secret-looking header and input values are not in the report.
	out := "*HEADER DESCRIPTION\nCustomer: LAB\nOP: cdc202d5123e20f62b6d676ac72cb318\nNote: aabbccddeeff00112233\nPIN1: 4321\nComment: 00112233445566778899001122334455\nIMSI: 99887766554433221100998877665544\n" +
		"Transport_key: 7\nvar_In:\n ICCID: 8999901000000001003\n IMSI: 001010000000500\n" +
		"var_Out: ICCID/IMSI/KI\n8999901000000001003 001010000000500 000102030405060708090a0b0c0d0e0f\n"
	f, err = Parse(strings.NewReader(out), Options{})
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(f.Report(5))
	js := string(b)
	for _, s := range []string{"cdc202d5", "aabbccddeeff", "4321", "0011223344556677", "9988776655"} {
		if strings.Contains(js, s) {
			t.Errorf("report shows header secret %s…", s)
		}
	}
	for _, s := range []string{`"7"`, "8999901000000001003", "LAB"} {
		if !strings.Contains(js, s) {
			t.Errorf("report hides %s", s)
		}
	}
	// 4: a malformed transport key spec never echoes its words.
	_, err = ParseTransportKey("0123456789abcdef alg=des")
	if err == nil || strings.Contains(err.Error(), "0123") {
		t.Errorf("bare key: %v", err)
	}
}
