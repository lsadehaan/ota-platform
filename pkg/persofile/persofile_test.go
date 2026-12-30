package persofile

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func parseFile(t *testing.T, name string, opts Options) *File {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	f, err := Parse(bytes.NewReader(b), opts)
	if err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return f
}

func unhex(t testing.TB, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// golden compares the masked report with testdata/<name>.report.json.
func golden(t *testing.T, name string, f *File) {
	t.Helper()
	got, err := json.MarshalIndent(f.Report(3), "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	got = append(got, '\n')
	path := filepath.Join("testdata", name+".report.json")
	if *update {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run with -update)", err)
	}
	if !bytes.Equal(got, want) {
		t.Errorf("%s report differs from %s:\n%s", name, path, got)
	}
}

// noKeysIn fails if any clear key of the synthetic cards appears in s.
func noKeysIn(t *testing.T, what, s string) {
	t.Helper()
	low := strings.ToLower(s)
	for _, c := range synthCards(3) {
		for _, k := range []string{c.ki, c.kic, c.kid, c.kik, c.psk} {
			if strings.Contains(low, k) {
				t.Errorf("%s shows a clear key", what)
			}
		}
	}
	for _, k := range []string{labTKDES, labTK3DES, labTKAES, labOP} {
		if strings.Contains(low, k) {
			t.Errorf("%s shows a transport key or the OP", what)
		}
	}
}

func TestGenericOUT(t *testing.T) {
	f := parseFile(t, "generic.out", Options{})
	if !f.OK() || len(f.Records) != 3 || f.Format != FormatOUT || f.Separator != "whitespace" {
		t.Fatalf("format %s sep %s cards %d issues %v", f.Format, f.Separator, len(f.Records), f.Issues)
	}
	c := synthCards(3)
	r := f.Records[1]
	if r.ICCID != c[1].iccid || r.IMSI != c[1].imsi || r.Ki.Hex() != c[1].ki || r.PIN1.Value() != "1234" || r.ADM1.Value() != c[1].adm1 {
		t.Errorf("record 2: %+v", r.Summary())
	}
	if ks := r.KeySet(1); ks == nil || ks.KIc.Hex() != c[1].kic || ks.KID.Hex() != c[1].kid || ks.KIK.Hex() != c[1].kik {
		t.Errorf("key set 1 wrong")
	}
	if ks := r.KeySet(2); ks == nil || ks.KIc.Hex() != c[1].kid {
		t.Errorf("key set 2 wrong")
	}
	if f.HeaderValue("quantity") != "3" || f.HeaderValue("PROFILE") != "TEST-PROFILE-A" || len(f.InputVars) != 2 {
		t.Errorf("header %v input %v", f.Header, f.InputVars)
	}
	golden(t, "generic.out", f)
	var txt bytes.Buffer
	f.Report(3).WriteText(&txt)
	noKeysIn(t, "text report", txt.String())
	js, _ := json.Marshal(f.Report(3))
	noKeysIn(t, "JSON report", string(js))
	noKeysIn(t, "%v of a record", fmt.Sprintf("%v %+v %#v %x %s", r, r, r, r.Ki, r.Ki))
}

func TestOPDerivesAndChecksOPc(t *testing.T) {
	// generic.out has OPc from labOP: the right OP checks, a wrong one fails.
	f := parseFile(t, "generic.out", Options{OP: unhex(t, labOP)})
	if !f.OK() || f.OPcDerived != 0 {
		t.Fatalf("right OP: %v", f.Issues)
	}
	f = parseFile(t, "generic.out", Options{OP: unhex(t, labTKAES)})
	if f.OK() || len(f.Records) != 0 {
		t.Fatalf("wrong OP accepted")
	}
	// order-echo.out has no OPc: derived per card.
	tk := mustTK(t, "key="+labTKDES+" alg=des id=7")
	f = parseFile(t, "order-echo.out", Options{TransportKeys: []*TransportKey{tk}, OP: unhex(t, labOP)})
	if !f.OK() || f.OPcDerived != 3 {
		t.Fatalf("derive: %d %v", f.OPcDerived, f.Issues)
	}
	want, _ := DeriveOPc(unhex(t, synthCards(3)[0].ki), unhex(t, labOP))
	if f.Records[0].OPc.Hex() != hex.EncodeToString(want) {
		t.Error("derived OPc wrong")
	}
}

// TS 35.208 test sets 1-4: OPc from K and OP.
func TestDeriveOPcVectors(t *testing.T) {
	for _, v := range [][3]string{
		{"465b5ce8b199b49faa5f0a2ee238a6bc", "cdc202d5123e20f62b6d676ac72cb318", "cd63cb71954a9f4e48a5994e37a02baf"},
		{"0396eb317b6d1c36f19c1c84cd6ffd16", "ff53bade17df5d4e793073ce9d7579fa", "53c15671c60a4b731c55b4a441c0bde2"},
		{"fec86ba6eb707ed08905757b1bb44b8f", "dbc59adcb6f9a0ef735477b7fadf8374", "1006020f0a478bf6b699f15c062e42b3"},
		{"9e5944aea94b81165c82fbf9f32db751", "223014c5806694c007ca1eeef57f004f", "a64a507ae1a2a98bb88eb4210135dc87"},
	} {
		got, err := DeriveOPc(unhex(t, v[0]), unhex(t, v[1]))
		if err != nil || hex.EncodeToString(got) != v[2] {
			t.Errorf("K %s: OPc %x, want %s", v[0], got, v[2])
		}
	}
}

func TestOrderEcho(t *testing.T) {
	// Without the transport key the KI column cannot be read as a key? It
	// can (16 bytes of hex), so the check is the key id and the result.
	tk := mustTK(t, "key="+labTKDES+" alg=des mode=ecb id=007")
	f := parseFile(t, "order-echo.out", Options{TransportKeys: []*TransportKey{tk}})
	if !f.OK() || len(f.Records) != 3 || f.InputRows != 3 || f.TransportKeyID != "7" {
		t.Fatalf("cards %d input rows %d tk %q issues %v", len(f.Records), f.InputRows, f.TransportKeyID, f.Issues)
	}
	c := synthCards(3)
	if r := f.Records[0]; r.ICCID != c[0].iccid || r.IMSI != c[2].imsi || r.Ki.Hex() != c[0].ki {
		t.Errorf("record 1: ICCID %s IMSI %s (pairing must stay as in the order)", r.ICCID, r.IMSI)
	}
	if f.HeaderValue("SMSC") != "+99900041" || f.HeaderValue("SIM Type") != "TEST SIM" {
		t.Errorf("header: %v", f.Header)
	}
	if u := f.Unmapped(); len(u) != 1 || u[0] != "Print_ref" {
		t.Errorf("unmapped %v", u)
	}
	golden(t, "order-echo.out", f)

	// A key with another id than the header's is refused.
	other := mustTK(t, "key="+labTKDES+" alg=des id=8")
	if f := parseFile(t, "order-echo.out", Options{TransportKeys: []*TransportKey{other}}); f.OK() {
		t.Error("transport key id 8 accepted for a file naming key 7")
	}
	// A pairing changed between the order and the card lines is an error.
	b, _ := os.ReadFile("testdata/order-echo.out")
	lines := strings.Split(string(b), "\n")
	last := len(lines) - 1
	lines[last] = c[0].imsi + lines[last][len(c[0].imsi):]
	f2, err := Parse(strings.NewReader(strings.Join(lines, "\n")), Options{TransportKeys: []*TransportKey{tk}})
	if err != nil || f2.OK() {
		t.Errorf("changed pairing accepted: %v", err)
	}
}

func TestPySimEncryptedCSV(t *testing.T) {
	f := parseFile(t, "pysim-encrypted.csv", Options{TransportKeys: []*TransportKey{mustTK(t, "key="+labTKAES+" preset=pysim fields=ki,opc")}, OP: unhex(t, labOP)})
	if !f.OK() || len(f.Records) != 3 || f.Format != FormatCSV || f.Separator != "," {
		t.Fatalf("issues %v", f.Issues)
	}
	if f.Records[2].Ki.Hex() != synthCards(3)[2].ki {
		t.Error("Ki not decrypted")
	}
	golden(t, "pysim-encrypted.csv", f)
	// The wrong key gives the wrong Ki; the OP check catches it.
	f = parseFile(t, "pysim-encrypted.csv", Options{TransportKeys: []*TransportKey{mustTK(t, "key="+labTK3DES+" preset=pysim")}, OP: unhex(t, labOP)})
	if f.OK() {
		t.Error("wrong transport key not detected")
	}
}

func TestPersoMachineCSV(t *testing.T) {
	tk := mustTK(t, "key="+labTK3DES+" alg=3des mode=ecb")
	f := parseFile(t, "perso-machine.csv", Options{TransportKeys: []*TransportKey{tk}})
	if !f.OK() || len(f.Records) != 3 || f.Separator != ";" {
		t.Fatalf("issues %v", f.Issues)
	}
	c := synthCards(3)
	r := f.Records[0]
	if r.ICCID != c[0].iccid || r.IMSI != c[0].imsi || r.PIN1.Value() != "1234" || r.PUK1.Value() != c[0].puk1 {
		t.Errorf("EF decoding: %s %s", r.ICCID, r.IMSI)
	}
	if ks := r.KeySet(1); ks == nil || ks.KIc.Hex() != c[0].kic || ks.KIK.Hex() != c[0].kik {
		t.Error("OTA keys not decrypted")
	}
	if r.Ki.Hex() != c[0].ki {
		t.Error("clear Ki must stay clear: the transport key covers only the e-prefixed columns")
	}
	if len(r.SCP81) != 1 || r.SCP81[0].KVN != SCP81KVN || r.SCP81[0].PSK.Hex() != c[0].psk || r.SCP81[0].Identity == "" {
		t.Errorf("SCP81: %+v", r.SCP81)
	}
	golden(t, "perso-machine.csv", f)
	// Without a transport key the e-columns are an error, not garbage.
	f = parseFile(t, "perso-machine.csv", Options{})
	if f.OK() {
		t.Error("encrypted columns accepted without a transport key")
	}
	// A wrong key fails the KCV check.
	f = parseFile(t, "perso-machine.csv", Options{TransportKeys: []*TransportKey{mustTK(t, "key="+labTKAES+" alg=3des")}})
	if f.OK() || !hasIssue(f, "key check value does not match") {
		t.Errorf("wrong key: %v", f.Issues)
	}
}

func hasIssue(f *File, sub string) bool {
	for _, i := range f.Issues {
		if strings.Contains(i.Message, sub) {
			return true
		}
	}
	return false
}

func TestNegativeFiles(t *testing.T) {
	for name, want := range map[string]struct {
		msg   string
		cards int
	}{
		"bad-luhn.out":      {"Luhn check digit does not match", 2},
		"bad-duplicate.out": {"also on line", 3},
		"bad-columns.out":   {"values, but", 2},
		"bad-keylength.out": {"15 bytes", 2},
	} {
		f := parseFile(t, name, Options{})
		if f.OK() || !hasIssue(f, want.msg) {
			t.Errorf("%s: want an error %q, got %v", name, want.msg, f.Issues)
		}
		if len(f.Records) != want.cards {
			t.Errorf("%s: the other cards must still be read (%d)", name, len(f.Records))
		}
	}
	f := parseFile(t, "bad-luhn.out", Options{LuhnWarnOnly: true})
	if !f.OK() || f.Warnings() == 0 {
		t.Errorf("Luhn warn-only: %v", f.Issues)
	}
}

func TestTolerance(t *testing.T) {
	c := synthCards(2)
	body := func(sep string) string {
		return c[0].iccid + sep + c[0].imsi + sep + c[0].ki + "\n" + c[1].iccid + sep + c[1].imsi + sep + c[1].ki + "\n"
	}
	for name, in := range map[string]string{
		"lower case var_out, semicolons": "var_out: iccid;imsi;ki\n" + body(";"),
		"VAR OUT =, tabs":                "VAR OUT = Iccid/Imsi/Ki\n" + body("\t"),
		"list on next line":              "* OUTPUT VARIABLES\nvar_Out:\nICCID/IMSI/\nKI\n" + body("  "),
		"comments between cards":         "var_Out: ICCID/IMSI/KI\n# first\n" + strings.Replace(body(" "), "\n", "\n// x\n\n", 1),
		"no header sections, CRLF, BOM":  "\ufeffvar_Out: ICCID/IMSI/KI\r\n" + strings.ReplaceAll(body(" "), "\n", "\r\n"),
		"CSV tab":                        "ICCID\tIMSI\tKi\n" + body("\t"),
		"CSV quoted, trailing comma":     "\"ICCID\",\"IMSI\",\"KI\",\n" + strings.ReplaceAll(body(","), "\n", ",\n"),
		"CSV whitespace":                 "ICCID IMSI KI\n" + body(" "),
		"trailing F on ICCID":            "var_Out: ICCID/IMSI/KI\n" + strings.Replace(body(" "), c[0].iccid, c[0].iccid+"F", 1),
		"mapping file names":             "var_Out: SIM_SERIAL/SUBSCRIBER_ID/AUTH_KEY\n" + body(" "),
	} {
		m := Mapping{}
		if strings.Contains(name, "mapping") {
			var err error
			m, err = ParseMapping(strings.NewReader("# vendor\nSIM_SERIAL = iccid\nsubscriber-id: imsi\nAuth Key, ki\n"))
			if err != nil {
				t.Fatal(err)
			}
		}
		f, err := Parse(strings.NewReader(in), Options{Mapping: m})
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		if !f.OK() || len(f.Records) != 2 || f.Records[1].Ki.Hex() != c[1].ki || f.Records[0].ICCID != c[0].iccid {
			t.Errorf("%s: %d cards, %v", name, len(f.Records), f.Issues)
		}
	}
}

func TestNotAPersoFile(t *testing.T) {
	for name, in := range map[string]string{
		"empty":        "",
		"binary":       "var_Out: ICCID\n\x00\x01",
		"prose":        "hello world\nthis is not a card file\n",
		"no var names": "var_Out:\n",
	} {
		if _, err := Parse(strings.NewReader(in), Options{}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := Parse(strings.NewReader("var_Out: ICCID/KI\n"+strings.Repeat("x", MaxLineLength+1)), Options{}); err == nil {
		t.Error("over-long line accepted")
	}
}

func TestTransportKeySpec(t *testing.T) {
	for _, bad := range []string{
		"",
		"alg=aes",
		"key=0011 alg=aes",
		"key=" + labTKAES,                       // alg missing
		"key=" + labTKAES + " alg=aes mode=ofb", // mode
		"key=" + labTKAES + " alg=aes mode=ecb iv=pysim", // iv without cbc
		"key=" + labTKDES + " alg=des preset=pysim",      // preset needs AES (16 bytes)
		"key=" + labTKAES + " alg=aes kcv=000000",        // wrong check value
		"key=" + labTKAES + " alg=aes colour=blue",       // unknown parameter
		"key=zz alg=aes",
	} {
		tk, err := ParseTransportKey(bad)
		if err == nil {
			t.Errorf("%q accepted", bad)
			continue
		}
		if strings.Contains(err.Error(), labTKAES) || strings.Contains(err.Error(), labTKDES) {
			t.Errorf("error shows the key: %v", err)
		}
		_ = tk
	}
	tk := mustTK(t, "key="+labTKAES+" alg=aes mode=cbc iv=zero kcv="+hex.EncodeToString(KCV(unhex(t, labTKAES)))+" fields=ki,kic:2 id=0x0A")
	d := tk.Describe()
	if strings.Contains(d, labTKAES) || !strings.Contains(d, "AES-CBC iv=zero") || !strings.Contains(d, "id 0x0A") {
		t.Errorf("describe: %s", d)
	}
	if !sameKeyID("0x0A", "10") && !sameKeyID("0x0a", "0A") {
		t.Error("key id compare")
	}
	keys, err := ParseTransportKeys(strings.NewReader("# two keys\nkey=" + labTKAES + " alg=aes fields=ki\nkey=" + labTKDES + " alg=des fields=kic\n"))
	if err != nil || len(keys) != 2 {
		t.Fatalf("%v", err)
	}
	if _, err := ParseTransportKeys(strings.NewReader("key=" + labTKAES + " alg=aes\nkey=" + labTKDES + " alg=des\n")); err == nil {
		t.Error("two keys without fields= accepted")
	}
	// m2 padding round trip with a 24-byte value under AES.
	tk = mustTK(t, "key="+labTKAES+" alg=aes mode=cbc pad=m2")
	pt := unhex(t, strings.Repeat("ab", 24))
	ct, _ := tk.Encrypt(pt)
	back, err := tk.Decrypt(ct)
	if err != nil || !bytes.Equal(back, pt) || len(ct) != 32 {
		t.Errorf("m2: %v", err)
	}
}

func TestKCV(t *testing.T) {
	// AES-128 FIPS-197 C.1 key encrypting zeros; DES/3DES zero-block KCVs.
	k := unhex(t, labTKAES)
	if MatchKCV(k, KCV(k)) != KCVAESZero || MatchKCV(k, KCVs(k)[KCVAESOnes]) != KCVAESOnes || MatchKCV(k, KCVs(k)[KCVDESZero]) != KCVDESZero {
		t.Error("KCV methods")
	}
	if MatchKCV(k, []byte{1, 2, 3}) != "" {
		t.Error("bad KCV matched")
	}
	if s := Secret(k).Masked(); !strings.HasPrefix(s, "16 bytes, KCV ") || strings.Contains(s, labTKAES) {
		t.Error(s)
	}
}

func TestMapping(t *testing.T) {
	for _, bad := range []string{"X = nonsense\n", "= ki\n", "X\n", "A = ki\na = opc\n", "A = kic:200\n", "A = pin1:enc\n", "A = kcv:imsi\n"} {
		if _, err := ParseMapping(strings.NewReader(bad)); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
	m, err := ParseMapping(strings.NewReader("OTA_A = kic:0x0B\nEnc_Ki = ki:enc\nK_CHK = kcv:ki\nNOISE = ignore\n"))
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"ota-a": "kic:11", "ENC KI": "ki", "kchk": "kcv:ki", "noise": "ignore",
		"KIC3": "kic:3", "eKID02": "kid:2", "OTA_KIK": "kik:1", "Op_C": "opc", "ISD_TLS_PSK": "psk:64", "PSK2": "psk:65",
		"PSK_IDENTITY": "psk_id:64", "KI_KCV": "kcv:ki", "KCV_KIC1": "kcv:kic:1", "UICC_SCP02_KIC1": "extra", "EF_SPN": "extra",
		"Ser_nb": "extra"} {
		f, ok := m.Resolve(name)
		if !ok || f.String() != want {
			t.Errorf("%s: %v %v, want %s", name, f, ok, want)
		}
	}
	if _, ok := m.Resolve("Print_ref"); ok {
		t.Error("Print_ref is not a known name")
	}
}

func TestLuhn(t *testing.T) {
	if !LuhnValid("89999010000000000997") || LuhnValid("89999010000000000990") || LuhnDigit("8999901000000000099") != '7' {
		t.Error("Luhn")
	}
}

func TestExportHasKeysReportDoesNot(t *testing.T) {
	f := parseFile(t, "generic.out", Options{})
	var b bytes.Buffer
	if err := f.WriteExport(&b); err != nil {
		t.Fatal(err)
	}
	var out struct {
		Report  Report
		Records []ExportRecord
	}
	if err := json.Unmarshal(b.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Records) != 3 || out.Records[0].Ki != synthCards(3)[0].ki || out.Records[0].KiKCV == "" || len(out.Records[0].KeySets) != 2 {
		t.Errorf("export: %+v", out.Records[0].ICCID)
	}
	recs, _ := json.Marshal(out.Records)
	if strings.Contains(string(recs), "pin") || strings.Contains(string(recs), "adm") {
		t.Error("export carries PINs or ADM codes")
	}
	f.Wipe()
	if !isZero(f.Records[0].Ki) {
		t.Error("Wipe left the key")
	}
}

func TestKeyFile(t *testing.T) {
	tk := mustTK(t, "key="+labTK3DES+" alg=3des id=12")
	f := parseFile(t, "keyfile.csv", Options{TransportKeys: []*TransportKey{tk}})
	if !f.OK() || len(f.Records) != 3 || !f.KeyFile || f.TransportKeyID != "12" {
		t.Fatalf("cards %d keyfile %v tk %q: %v", len(f.Records), f.KeyFile, f.TransportKeyID, f.Issues)
	}
	c := synthCards(3)
	r := f.Records[0]
	if len(r.KeySets) != 2 {
		t.Fatalf("card 1 key sets: %d", len(r.KeySets))
	}
	k1, k2 := r.KeySet(1), r.KeySet(2)
	if k1.KIc.Hex() != c[0].kic || k1.KIK.Hex() != c[0].kik || k1.KIcAlg != "3des" || k1.SPI != "1221" || *k1.Counter != 0 || k1.TARs[0] != "b00010" {
		t.Errorf("key set 1: %+v", r.Summary())
	}
	if k2.KIc.Hex() != c[0].kid || k2.KIDAlg != "aes" || len(k2.TARs) != 2 || k2.Counter != nil {
		t.Errorf("key set 2: %+v", r.Summary())
	}
	if *f.Records[2].KeySet(1).Counter != 2 {
		t.Error("counter of card 3")
	}
	golden(t, "keyfile.csv", f)

	// The key named by the file must be the one given.
	if f := parseFile(t, "keyfile.csv", Options{TransportKeys: []*TransportKey{mustTK(t, "key="+labTK3DES+" alg=3des id=13")}}); f.OK() {
		t.Error("key id 13 accepted for a file naming 12")
	}
	// Without a transport key the :enc and directive columns are errors.
	if f := parseFile(t, "keyfile.csv", Options{}); f.OK() {
		t.Error("encrypted key file accepted without a transport key")
	}

	for name, in := range map[string]string{
		"key set twice":  "ICCID,KVN,KIC\n" + c[0].iccid + ",1," + c[0].kic + "\n" + c[0].iccid + ",1," + c[0].kid + "\n",
		"IMSI conflict":  "ICCID,IMSI,KVN,KIC\n" + c[0].iccid + "," + c[0].imsi + ",1," + c[0].kic + "\n" + c[0].iccid + "," + c[1].imsi + ",2," + c[0].kid + "\n",
		"bare hex KVN":   "ICCID,KVN,KIC\n" + c[0].iccid + ",0B," + c[0].kic + "\n",
		"KVN 0":          "ICCID,KVN,KIC\n" + c[0].iccid + ",0," + c[0].kic + "\n",
		"AES with 8":     "ICCID,KVN,ALG,KIC\n" + c[0].iccid + ",1,aes," + c[0].kic[:16] + "\n",
		"bad TAR":        "ICCID,KVN,TAR,KIC\n" + c[0].iccid + ",1,B000," + c[0].kic + "\n",
		"keylen":         "ICCID,KVN,KEYLEN,KIC\n" + c[0].iccid + ",1,24," + c[0].kic + "\n",
		"enc on non-key": "ICCID,KVN,TAR:enc\n" + c[0].iccid + ",1,b00010\n",
	} {
		f, err := Parse(strings.NewReader(in), Options{})
		if err == nil && f.OK() {
			t.Errorf("%s: accepted", name)
		}
	}
	// Suffix form: KIC_KVN1/KID_KVN1 and KIC_KVN2 in one row.
	in := "ICCID,KIC_KVN1,KID_KVN1,KIC_KVN2\n" + c[0].iccid + "," + c[0].kic + "," + c[0].kid + "," + c[0].kik + "\n"
	f, err := Parse(strings.NewReader(in), Options{})
	if err != nil || !f.OK() || len(f.Records[0].KeySets) != 2 || f.Records[0].KeySet(2).KIc.Hex() != c[0].kik {
		t.Errorf("suffix form: %v %v", err, f.Issues)
	}
}

func TestTemplate(t *testing.T) {
	f, err := Parse(strings.NewReader(KeyFileTemplate()), Options{OP: unhex(t, labOP)})
	if err != nil || !f.OK() || len(f.Records) != 1 {
		t.Fatalf("template: %v %v", err, f.Issues)
	}
	r := f.Records[0]
	if len(r.KeySets) != 1 || len(r.SCP81) != 1 || r.SCP81[0].KVN != 64 || len(r.KeySets[0].TARs) != 2 || r.MSISDN == "" {
		t.Errorf("template card: %+v", r.Summary())
	}
	golden(t, "template.csv", f)
}

// A profile column, a shared IMSI, the ICCID's filler, and more issues than
// are listed.
func TestCardFile(t *testing.T) {
	var b strings.Builder
	b.WriteString("iccid,imsi,msisdn,profile_name,kic,kid\n")
	key := strings.Repeat("ab", 16)
	n := MaxIssues + 50
	for i := range n {
		fmt.Fprintf(&b, "7999%015dF,001010000000001,%d,lab,%s,%s\n", i, 1000+i, key, key) // warns: does not start with 89
	}
	b.WriteString("7999999999999999999,12,77,lab,xx,\n")
	f, err := Parse(strings.NewReader(b.String()), Options{LuhnWarnOnly: true, SharedIMSI: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(f.Records) != n || f.Rejected != 1 || f.Errors() == 0 || f.Warnings() < n {
		t.Fatalf("cards %d rejected %d errors %d warnings %d", len(f.Records), f.Rejected, f.Errors(), f.Warnings())
	}
	if r := f.Records[0]; r.Profile != "lab" || !r.ICCIDFiller || strings.HasSuffix(r.ICCID, "F") {
		t.Fatalf("record %q filler %v profile %q", r.ICCID, r.ICCIDFiller, r.Profile)
	}
	if !f.Has(KindProfile) || f.Has(KindKi) {
		t.Fatal("Has")
	}
	if f, _ := Parse(strings.NewReader(b.String()), Options{LuhnWarnOnly: true}); len(f.Records) != 1 {
		t.Fatalf("%d cards with one IMSI, want 1", len(f.Records))
	}
}
