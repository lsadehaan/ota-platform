package expanded

import (
	"bytes"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
)

func h(t testing.TB, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(strings.ReplaceAll(s, " ", ""))
	if err != nil {
		t.Fatalf("bad hex %q: %v", s, err)
	}
	return b
}

func TestEncodeScriptForms(t *testing.T) {
	sel := h(t, "00A4000C023F00")
	rd := h(t, "00B0000000")
	ind, err := EncodeAPDUs(Indefinite, sel, rd)
	if err != nil {
		t.Fatal(err)
	}
	if want := h(t, "AE80 2207 00A4000C023F00 2205 00B0000000 0000"); !bytes.Equal(ind, want) {
		t.Fatalf("indefinite = %X, want %X", ind, want)
	}
	def, err := EncodeAPDUs(Definite, sel, rd)
	if err != nil {
		t.Fatal(err)
	}
	if want := h(t, "AA10 2207 00A4000C023F00 2205 00B0000000"); !bytes.Equal(def, want) {
		t.Fatalf("definite = %X, want %X", def, want)
	}
	for _, b := range [][]byte{ind, def} {
		s, err := ParseScript(b)
		if err != nil {
			t.Fatalf("ParseScript(%X): %v", b, err)
		}
		if len(s.Commands) != 2 || !bytes.Equal(s.Commands[0].Value, sel) {
			t.Fatalf("ParseScript(%X) = %+v", b, s)
		}
	}
}

func TestEncodeScriptLongLengths(t *testing.T) {
	// UPDATE BINARY with 255 data bytes: C-APDU of 260 bytes -> '22 82 01 04'.
	apdu := append(h(t, "00D60000FF"), bytes.Repeat([]byte{0x5A}, 255)...)
	b, err := EncodeAPDUs(Definite, apdu)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(b, h(t, "AA82010822820104 00D60000FF")) {
		t.Fatalf("prefix = %X", b[:12])
	}
	// 128-byte C-APDU -> '22 81 80'.
	apdu = append(h(t, "00D600007B"), bytes.Repeat([]byte{1}, 0x7B)...)
	b, _ = EncodeAPDUs(Indefinite, apdu)
	if !bytes.HasPrefix(b, h(t, "AE80 228180")) {
		t.Fatalf("prefix = %X", b[:5])
	}
}

func TestEncodeScriptRules(t *testing.T) {
	cases := []struct {
		name string
		cmds []Command
	}{
		{"empty", nil},
		{"short apdu", []Command{APDU(h(t, "00A400"))}},
		{"lc mismatch", []Command{APDU(h(t, "00D6000003AABB"))}},
		{"chaining not first", []Command{APDU(h(t, "00A40000")), ScriptChaining(ChainFirstDeleteOnReset)}},
		{"unknown tag", []Command{{Tag: 0x24, Value: []byte{1}}}},
		{"empty immediate action", []Command{ImmediateAction(nil)}},
	}
	for _, c := range cases {
		if _, err := EncodeScript(Indefinite, c.cmds); !errors.Is(err, ErrInvalidScript) {
			t.Errorf("%s: err = %v", c.name, err)
		}
	}
	ok := []Command{ScriptChaining(ChainFirstDeleteOnReset), ImmediateAction([]byte{0x81}), ErrorAction(nil), APDU(h(t, "80CA00E000"))}
	b, err := EncodeScript(Definite, ok)
	if err != nil {
		t.Fatal(err)
	}
	if want := h(t, "AA0F 830101 810181 8200 2205 80CA00E000"); !bytes.Equal(b, want) {
		t.Fatalf("= %X, want %X", b, want)
	}
}

// SGP.11 v4.2.2 Annex E expected responses: R_AF_9000 and R_AB_9000 (the
// latter codes the executed count on two bytes).
func TestParseSGP11Responses(t *testing.T) {
	r, err := ParseResponse(h(t, "AF 80 23 02 90 00 00 00"))
	if err != nil {
		t.Fatal(err)
	}
	if r.Coding != Indefinite || r.HasExecuted || len(r.RAPDUs) != 1 || r.RAPDUs[0].SW != 0x9000 {
		t.Fatalf("R_AF_9000 = %+v", r)
	}
	r, err = ParseResponse(h(t, "AB 08 80 02 00 01 23 02 90 00"))
	if err != nil {
		t.Fatal(err)
	}
	if r.Coding != Definite || !r.HasExecuted || r.Executed != 1 || len(r.RAPDUs) != 1 || r.RAPDUs[0].SW != 0x9000 {
		t.Fatalf("R_AB_9000 = %+v", r)
	}
}

func TestParseResponseLongRAPDU(t *testing.T) {
	data := bytes.Repeat([]byte{0xA5}, 300)
	resp := &Response{Coding: Indefinite, RAPDUs: []RAPDU{{Data: data, SW: 0x9000}}}
	b := EncodeResponse(resp)
	if !bytes.HasPrefix(b, h(t, "AF80 2382012E")) {
		t.Fatalf("prefix %X", b[:6])
	}
	r, err := ParseResponse(b)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(r.RAPDUs[0].Data, data) || r.RAPDUs[0].SW != 0x9000 {
		t.Fatal("long R-APDU not decoded")
	}
}

func TestParseResponseErrors(t *testing.T) {
	bad := []string{
		"",
		"AF",
		"AF 81 23 02 90 00 00 00",         // not the indefinite marker
		"AF 80 23 02 90 00",               // no end of contents
		"AF 80 80 01 01 23 02 90 00 0000", // count in indefinite form
		"AB 04 23 02 90 00",               // definite without count
		"AB 05 80 01 01 23 02",            // length overrun
		"AB 06 80 01 01 23 01 90",         // R-APDU shorter than SW
		"AF 80 23 02 90 00 90 01 01 23 02 90 00 00 00", // data after bad format
		"AF 80 24 02 90 00 00 00",                      // unknown tag
		"AA 05 80 01 01 23 00",                         // command template
		"AB 82 00 05 80 01 01 23 02",                   // wrong total
	}
	for _, s := range bad {
		if _, err := ParseResponse(h(t, s)); err == nil {
			t.Errorf("ParseResponse(%s) accepted", s)
		}
	}
}

func scriptOf(t *testing.T, coding Coding, cmds ...Command) *Script {
	t.Helper()
	b, err := EncodeScript(coding, cmds)
	if err != nil {
		t.Fatal(err)
	}
	s, err := ParseScript(b)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// Definite form: case 1/3 C-APDUs get no R-APDU unless they are the last
// executed one (TS 102 226 table 5.10).
func TestAttributeDefiniteSkipsCase13(t *testing.T) {
	sel := APDU(h(t, "00A4000C026F7B"))   // case 3
	upd := APDU(h(t, "00D6000003010203")) // case 3
	rd := APDU(h(t, "00B0000003"))        // case 2
	vfy := APDU(h(t, "0020000A"))         // case 1
	s := scriptOf(t, Definite, sel, rd, upd, vfy)
	// All four ran: R-APDUs for rd (case 2) and vfy (last).
	resp := &Response{Coding: Definite, Executed: 4, HasExecuted: true, RAPDUs: []RAPDU{
		{Data: h(t, "010203"), SW: 0x9000}, {SW: 0x9000},
	}}
	o, err := Attribute(s, resp)
	if err != nil {
		t.Fatal(err)
	}
	if o.Results[0].Response != nil || o.Results[2].Response != nil {
		t.Fatal("case 3 C-APDUs got an R-APDU")
	}
	if !bytes.Equal(o.Results[1].Response.Data, h(t, "010203")) || o.Results[3].Response.SW != 0x9000 || !o.OK() {
		t.Fatalf("outcome %+v", o)
	}
	// Stopped after the UPDATE failed: 3 executed, R-APDUs rd + upd (last).
	resp = &Response{Coding: Definite, Executed: 3, HasExecuted: true, RAPDUs: []RAPDU{
		{Data: h(t, "010203"), SW: 0x9000}, {SW: 0x6982},
	}}
	o, err = Attribute(s, resp)
	if err != nil {
		t.Fatal(err)
	}
	if o.Results[2].Response.SW != 0x6982 || o.Results[3].Executed || o.OK() || o.Last.SW != 0x6982 {
		t.Fatalf("outcome %+v", o)
	}
	// A server that expected one R-APDU per C-APDU would attribute 6982 to
	// the READ; Attribute refuses a count that does not fit.
	resp.RAPDUs = append(resp.RAPDUs, RAPDU{SW: 0x9000})
	if _, err := Attribute(s, resp); !errors.Is(err, ErrMismatch) {
		t.Fatalf("err = %v", err)
	}
}

func TestAttributeDefiniteLastIsCase4Once(t *testing.T) {
	s := scriptOf(t, Definite, APDU(h(t, "00A4000C023F00")), APDU(h(t, "80CA00E000")))
	resp := &Response{Coding: Definite, Executed: 2, HasExecuted: true, RAPDUs: []RAPDU{{Data: h(t, "E000"), SW: 0x9000}}}
	o, err := Attribute(s, resp)
	if err != nil || o.Results[0].Response != nil || o.Results[1].Response == nil {
		t.Fatalf("o=%+v err=%v", o, err)
	}
}

func TestAttributeIndefinite(t *testing.T) {
	s := scriptOf(t, Indefinite, APDU(h(t, "00A4000C026F7B")), APDU(h(t, "00D6000003010203")), APDU(h(t, "00B0000003")))
	resp := &Response{Coding: Indefinite, RAPDUs: []RAPDU{{SW: 0x9000}, {SW: 0x9000}, {Data: h(t, "010203"), SW: 0x9000}}}
	o, err := Attribute(s, resp)
	if err != nil || !o.OK() || o.ExecutedCommands != 3 {
		t.Fatalf("o=%+v err=%v", o, err)
	}
	resp = &Response{Coding: Indefinite, RAPDUs: []RAPDU{{SW: 0x6A82}}}
	o, err = Attribute(s, resp)
	if err != nil || o.OK() || o.Results[1].Executed || o.Last.SW != 0x6A82 {
		t.Fatalf("o=%+v err=%v", o, err)
	}
	if _, err := Attribute(s, &Response{Coding: Definite, HasExecuted: true}); !errors.Is(err, ErrMismatch) {
		t.Fatal("coding mismatch accepted")
	}
}

func TestAttributeBadFormat(t *testing.T) {
	s := scriptOf(t, Definite, APDU(h(t, "00A4000C023F00")), ImmediateAction([]byte{0x7F}))
	bf := byte(BadFormatUnknownTag)
	// Both counted, the second is the malformed one; no R-APDU for the case 3 SELECT.
	o, err := Attribute(s, &Response{Coding: Definite, Executed: 2, HasExecuted: true, BadFormat: &bf})
	if err != nil {
		t.Fatal(err)
	}
	if !o.Results[0].Executed || o.OK() || o.BadFormat == nil {
		t.Fatalf("o=%+v", o)
	}
}

func TestClassifyAPDU(t *testing.T) {
	for s, want := range map[string]APDUCase{
		"00A40000":                  Case1,
		"00B0000000":                Case2,
		"00A4000C023F00":            Case3,
		"00A4000402 3F00 00":        Case4,
		"00B0000000 0100":           Case2, // extended Le
		"00D6000000 0002 AABB":      Case3,
		"00D6000000 0002 AABB 0000": Case4,
	} {
		got, err := ClassifyAPDU(h(t, s))
		if err != nil || got != want {
			t.Errorf("%s: %v %v, want %v", s, got, err, want)
		}
	}
	for _, s := range []string{"00A400", "00D6000000 01"} {
		if _, err := ClassifyAPDU(h(t, s)); err == nil {
			t.Errorf("%s accepted", s)
		}
	}
}

func TestMinimalCount(t *testing.T) {
	for n, want := range map[int]string{0: "00", 1: "01", 127: "7f", 128: "0080", 300: "012c"} {
		if got := hex.EncodeToString(minimalUint(n)); got != want {
			t.Errorf("%d: %s, want %s", n, got, want)
		}
	}
	r := &Response{Coding: Definite, Executed: 200, HasExecuted: true}
	p, err := ParseResponse(EncodeResponse(r))
	if err != nil || p.Executed != 200 {
		t.Fatalf("%v %+v", err, p)
	}
}
