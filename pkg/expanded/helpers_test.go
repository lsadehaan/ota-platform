package expanded

import (
	"encoding/hex"
	"strings"
	"testing"
)

func hexDecodeLoose(s string) ([]byte, error) {
	return hex.DecodeString(strings.NewReplacer(" ", "", "\n", "", "\t", "").Replace(s))
}

// addVectorSeeds adds the golden expanded-format vectors (G5) as fuzz seeds.
func addVectorSeeds(f *testing.F, responses bool) {
	for _, v := range loadG5(f) {
		if responses && v.response != nil {
			f.Add(v.response)
		}
		if !responses && v.script != nil {
			f.Add(v.script)
		}
	}
}
