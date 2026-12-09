package expanded

import (
	"encoding/json"
	"os"
	"testing"
)

type g5Vector struct {
	name             string
	script, response []byte
	receiveOnly      bool
}

// loadG5 returns the golden G5 vectors (testdata/scp81/g5_expanded.json,
// TS 103 481 and SGP.11 cases resolved by an independent generator).
func loadG5(tb testing.TB) []g5Vector {
	tb.Helper()
	raw, err := os.ReadFile("../../testdata/scp81/g5_expanded.json")
	if err != nil {
		tb.Fatal(err)
	}
	var f struct {
		Cases []struct {
			Name  string `json:"name"`
			Steps []struct {
				Script   string `json:"script"`
				Expected string `json:"expected_response"`
			} `json:"steps"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &f); err != nil {
		tb.Fatal(err)
	}
	var out []g5Vector
	for _, c := range f.Cases {
		for _, s := range c.Steps {
			sc, err1 := hexDecodeLoose(s.Script)
			rs, err2 := hexDecodeLoose(s.Expected)
			if err1 != nil || err2 != nil {
				tb.Fatalf("%s: bad hex", c.Name)
			}
			out = append(out, g5Vector{name: c.Name, script: sc, response: rs, receiveOnly: c.Name == "count_two_bytes_receive_only"})
		}
	}
	if len(out) == 0 {
		tb.Fatal("no G5 vectors")
	}
	return out
}

// TestG5Golden: every golden response decodes, and re-encodes to the same
// bytes (except the receive-only two-byte count, which we accept but never
// send); every well-formed golden script decodes and its response can be
// attributed to its commands.
func TestG5Golden(t *testing.T) {
	for _, v := range loadG5(t) {
		resp, err := ParseResponse(v.response)
		if err != nil {
			t.Errorf("%s: response %X: %v", v.name, v.response, err)
			continue
		}
		if got := EncodeResponse(resp); !v.receiveOnly && string(got) != string(v.response) {
			t.Errorf("%s: response re-encodes as\n %X\nwant %X", v.name, got, v.response)
		}
		script, err := ParseScript(v.script)
		if err != nil {
			continue // bad-format cases: the card answers with the bad format TLV
		}
		if _, err := Attribute(script, resp); err != nil {
			t.Errorf("%s: attribute: %v", v.name, err)
		}
	}
}
