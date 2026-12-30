package persofile

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// FuzzParse: Parse never panics, keeps its limits, and its report never
// carries the clear value of a key it decrypted or read. The seeds (every
// synthetic file in testdata/ and a few edge cases) run in every plain go
// test; the beta and release tiers fuzz it for 5 minutes and 1 hour.
func FuzzParse(f *testing.F) {
	names, _ := filepath.Glob(filepath.Join("testdata", "*"))
	for _, n := range names {
		if strings.HasSuffix(n, ".json") {
			continue
		}
		b, err := os.ReadFile(n)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(b, uint8(0))
		f.Add(b, uint8(1))
	}
	for _, s := range []string{"", "var_Out:", "var_Out: ICCID\n1", "ICCID,IMSI\n\"", "*\n*\nvar_In: A/B\n1 2\nvar_Out: KI\n1 2 3",
		"var_Out: ICCID/KIC1_KCV/KIC1\n89 00 00", "ICCID;eKI\n8999;00\n"} {
		f.Add([]byte(s), uint8(0))
	}
	tkDES := mustTK(f, "key="+labTKDES+" alg=des")
	tkAES := mustTK(f, "key="+labTKAES+" alg=aes mode=cbc pad=m2")
	f.Fuzz(func(t *testing.T, data []byte, mode uint8) {
		opts := Options{LuhnWarnOnly: mode&2 != 0}
		if mode&1 != 0 {
			opts.TransportKeys = []*TransportKey{tkDES}
		}
		if mode&4 != 0 {
			opts.TransportKeys = []*TransportKey{tkAES}
		}
		if mode&8 != 0 {
			opts.OP = Secret(bytes.Repeat([]byte{0x5a}, 16))
		}
		file, err := Parse(bytes.NewReader(data), opts)
		if err != nil {
			return
		}
		if len(file.Records) > MaxRecords || len(file.Variables) > MaxColumns || len(file.Issues) > 2*MaxIssues+2 {
			t.Fatalf("limits: %d records %d variables %d issues", len(file.Records), len(file.Variables), len(file.Issues))
		}
		rep, err := json.Marshal(file.Report(5))
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range file.Records {
			if r.ICCID == "" {
				t.Fatal("record without ICCID")
			}
			for _, k := range []Secret{r.Ki, r.OPc, r.OP} {
				if len(k) >= 8 && bytes.Contains(bytes.ToLower(rep), []byte(k.Hex())) && !bytes.Contains(bytes.ToLower(data), []byte(k.Hex())) {
					t.Fatal("report shows a decrypted key")
				}
			}
		}
	})
}
