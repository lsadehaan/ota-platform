package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	testdata = "../testdata"
	tkDES    = "0123456789abcdef"
	tk3DES   = "0123456789abcdeffedcba9876543210"
	labOP    = "cdc202d5123e20f62b6d676ac72cb318"
)

func runCLI(t *testing.T, stdin string, args ...string) (int, string, string) {
	t.Helper()
	var out, errOut bytes.Buffer
	code := Run(args, strings.NewReader(stdin), &out, &errOut)
	return code, out.String(), errOut.String()
}

func TestCheck(t *testing.T) {
	code, out, _ := runCLI(t, "", "check", filepath.Join(testdata, "generic.out"))
	if code != 0 || !strings.Contains(out, "cards: 3 accepted of 3 lines") {
		t.Fatalf("exit %d:\n%s", code, out)
	}
	code, out, _ = runCLI(t, "", "check", filepath.Join(testdata, "bad-luhn.out"))
	if code != 1 || !strings.Contains(out, "Luhn") {
		t.Errorf("bad file: exit %d", code)
	}
	if code, _, _ := runCLI(t, "", "check"); code != 2 {
		t.Error("usage")
	}
}

func TestSecretsFromStdinNeverPrinted(t *testing.T) {
	in := "tk: key=" + tkDES + " alg=des id=7\nop: " + labOP + "\n"
	code, out, errOut := runCLI(t, in, "check", "-secrets-stdin", filepath.Join(testdata, "order-echo.out"))
	if code != 0 || !strings.Contains(out, "OPc derived from the OP given: 3 cards") {
		t.Fatalf("exit %d:\n%s%s", code, out, errOut)
	}
	for _, s := range []string{tkDES, labOP, "6b42f3b261d0b887"} {
		if strings.Contains(strings.ToLower(out+errOut), s) {
			t.Errorf("output shows a secret")
		}
	}
	// A typed OP with the wrong check value is refused.
	if code, _, errOut := runCLI(t, "op: "+labOP+" kcv=000000\n", "check", "-secrets-stdin", filepath.Join(testdata, "generic.out")); code != 2 || strings.Contains(errOut, labOP) {
		t.Errorf("wrong OP KCV: exit %d", code)
	}
}

func TestSecretsFromEnvAndFile(t *testing.T) {
	t.Setenv("PERSOFILE_TK", "key="+tk3DES+" alg=3des id=12")
	code, out, _ := runCLI(t, "", "check", filepath.Join(testdata, "keyfile.csv"))
	if code != 0 || !strings.Contains(out, "key file:") {
		t.Fatalf("env: exit %d\n%s", code, out)
	}
	dir := t.TempDir()
	p := filepath.Join(dir, "tk")
	if err := os.WriteFile(p, []byte("# lab key\nkey="+tk3DES+" alg=3des id=11\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, out, _ := runCLI(t, "", "check", "-tk-file", p, filepath.Join(testdata, "keyfile.csv")); code != 1 || !strings.Contains(out, "names transport key 12") {
		t.Errorf("file with id 11: exit %d", code)
	}
}

func TestExport(t *testing.T) {
	code, out, _ := runCLI(t, "", "export", filepath.Join(testdata, "generic.out"))
	if code != 0 {
		t.Fatal(code)
	}
	var e struct {
		Records []struct {
			ICCID, Ki string
		}
	}
	if err := json.Unmarshal([]byte(out), &e); err != nil || len(e.Records) != 3 || len(e.Records[0].Ki) != 32 {
		t.Errorf("export: %v", err)
	}
}

func TestTemplateAndAliases(t *testing.T) {
	_, out, _ := runCLI(t, "", "template")
	if !strings.Contains(out, "ICCID,IMSI,MSISDN,KI,OPC,KVN") {
		t.Error(out)
	}
	_, out, _ = runCLI(t, "", "aliases")
	if !strings.Contains(out, "PIN_ADM") && !strings.Contains(out, "PINADM") {
		t.Error(out)
	}
}

type upper struct{}

func (upper) Name() string         { return "test format" }
func (upper) Detect(b []byte) bool { return bytes.HasPrefix(b, []byte("TEST-FORMAT")) }
func (upper) Convert(b []byte) (string, error) {
	return strings.TrimPrefix(string(b), "TEST-FORMAT\n"), nil
}

func TestConverter(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "x")
	body, _ := os.ReadFile(filepath.Join(testdata, "generic.out"))
	if err := os.WriteFile(p, append([]byte("TEST-FORMAT\n"), body...), 0o600); err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	if code := Run([]string{"check", p}, strings.NewReader(""), &out, &errOut, upper{}); code != 0 || !strings.Contains(errOut.String(), "read as test format") {
		t.Errorf("exit %d %s", code, errOut.String())
	}
}
