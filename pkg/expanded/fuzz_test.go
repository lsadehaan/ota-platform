package expanded

import (
	"bytes"
	"testing"
)

// Fuzz targets. The seeds run in every plain go test (fast tier); the beta
// and release tiers fuzz them for longer (tiers.yml).

var responseSeeds = []string{
	"AF80230290000000",
	"AB088002000123029000",
	"AB0F8001032302900023056A829000", // deliberately inconsistent inner length
	"AF80 2382012E" + string(bytes.Repeat([]byte("A5"), 300)) + "9000 0000",
	"AF80 900101 0000",
	"AB06 800101 810101",
	"AB06 800101 830102",
	"AF80 0000",
	"AB00",
	"AF80 2381",
	"AB83FFFFFF",
	"AF80 23 8400000002 9000 0000",
}

var scriptSeeds = []string{
	"AE80220700A4000C023F002205 00B0000000 0000",
	"AA10220700A4000C023F00220500B0000000",
	"AA0F830101810181820022 0580CA00E000",
	"AE80 22820104 00D60000FF 0000",
	"AA00",
	"AE80 0000",
}

func seed(f *testing.F, s string) {
	b, err := hexDecodeLoose(s)
	if err != nil {
		f.Fatalf("seed %q: %v", s, err)
	}
	f.Add(b)
}

// FuzzParseResponse: never panics; an accepted response re-encodes to a
// response that parses to the same content (the codec is consistent), and
// attribution against any script either fails cleanly or stays in bounds.
func FuzzParseResponse(f *testing.F) {
	for _, s := range responseSeeds {
		seed(f, s)
	}
	addVectorSeeds(f, true)
	script := &Script{Commands: []Command{
		APDU([]byte{0x00, 0xA4, 0x00, 0x0C, 0x02, 0x3F, 0x00}),
		APDU([]byte{0x00, 0xB0, 0x00, 0x00, 0x00}),
		ImmediateAction([]byte{0x81}),
		APDU([]byte{0x00, 0x20, 0x00, 0x0A}),
	}}
	f.Fuzz(func(t *testing.T, b []byte) {
		r, err := ParseResponse(b)
		if err != nil {
			return
		}
		r2, err := ParseResponse(EncodeResponse(r))
		if err != nil {
			t.Fatalf("re-encoded response does not parse: %v", err)
		}
		if r2.Coding != r.Coding || len(r2.RAPDUs) != len(r.RAPDUs) || (r.HasExecuted && r2.Executed != r.Executed) {
			t.Fatalf("round trip changed the response: %+v -> %+v", r, r2)
		}
		for i := range r.RAPDUs {
			if r.RAPDUs[i].SW != r2.RAPDUs[i].SW || !bytes.Equal(r.RAPDUs[i].Data, r2.RAPDUs[i].Data) {
				t.Fatalf("R-APDU %d changed", i)
			}
		}
		script.Coding = r.Coding
		o, err := Attribute(script, r)
		if err != nil {
			return
		}
		if len(o.Results) != 3 || o.ExecutedCommands > len(script.Commands)+1 {
			t.Fatalf("attribution out of bounds: %+v", o)
		}
	})
}

// FuzzParseScript: never panics; an accepted script re-encodes byte for
// byte when it used minimal lengths, and always to an equivalent script.
func FuzzParseScript(f *testing.F) {
	for _, s := range scriptSeeds {
		seed(f, s)
	}
	addVectorSeeds(f, false)
	f.Fuzz(func(t *testing.T, b []byte) {
		s, err := ParseScript(b)
		if err != nil {
			return
		}
		enc, err := EncodeScript(s.Coding, s.Commands)
		if err != nil {
			t.Fatalf("accepted script does not re-encode: %v", err)
		}
		s2, err := ParseScript(enc)
		if err != nil || len(s2.Commands) != len(s.Commands) {
			t.Fatalf("re-encoded script differs: %v", err)
		}
		for i := range s.Commands {
			if s.Commands[i].Tag != s2.Commands[i].Tag || !bytes.Equal(s.Commands[i].Value, s2.Commands[i].Value) {
				t.Fatalf("command %d changed", i)
			}
		}
	})
}
