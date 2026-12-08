// Package expanded encodes and decodes the Expanded Remote Application data
// format of ETSI TS 102 226 clause 5.2: the command scripting template ('AA'
// definite length, 'AE 80 ... 00 00' indefinite length) and the response
// scripting template ('AB' / 'AF 80 ... 00 00'). Tag values are those of
// ETSI TS 101 220 tables 7.18 to 7.20.
//
// It is used for RAM/RFM over HTTP (GlobalPlatform Amendment B 3.4), where
// SGP.02 2.4.4.4 requires the indefinite length variant, and for expanded
// format SMS (TAR B20100 and the B001xx RFM TARs).
package expanded

import (
	"errors"
	"fmt"
)

// Template tags (TS 101 220 table 7.18).
const (
	TagCommandDefinite    = 0xAA
	TagResponseDefinite   = 0xAB
	TagCommandIndefinite  = 0xAE
	TagResponseIndefinite = 0xAF
)

// Command scripting template content tags (TS 101 220 table 7.19). The CR
// flag is 0 in these templates.
const (
	TagCAPDU           = 0x22
	TagImmediateAction = 0x81
	TagErrorAction     = 0x82
	TagScriptChaining  = 0x83
)

// Response scripting template content tags (TS 101 220 table 7.20).
const (
	TagRAPDU                   = 0x23
	TagExecutedCount           = 0x80
	TagImmediateActionResponse = 0x81
	TagScriptChainingResponse  = 0x83
	TagBadFormat               = 0x90
)

// Bad format error types (TS 102 226 table 5.12).
const (
	BadFormatUnknownTag     = 0x01
	BadFormatWrongLength    = 0x02
	BadFormatLengthNotFound = 0x03
)

// Script chaining values (TS 102 226 5.2.1.4).
const (
	ChainFirstDeleteOnReset = 0x01
	ChainFirstKeepOnReset   = 0x11
	ChainSubsequentMore     = 0x02
	ChainSubsequentLast     = 0x03
)

// Coding is the length coding of a scripting template.
type Coding int

const (
	// Indefinite: 'AE 80 ... 00 00' / 'AF 80 ... 00 00'. Required over HTTPS
	// by SGP.02 2.4.4.4 and recommended by TS 102 226 5.2.1.0.
	Indefinite Coding = iota
	// Definite: 'AA L ...' / 'AB L ...'.
	Definite
)

func (c Coding) String() string {
	if c == Definite {
		return "definite"
	}
	return "indefinite"
}

// Command is one Command TLV of a command script.
type Command struct {
	Tag   byte // TagCAPDU, TagImmediateAction, TagErrorAction or TagScriptChaining
	Value []byte
}

// APDU returns a C-APDU Command TLV.
func APDU(apdu []byte) Command { return Command{Tag: TagCAPDU, Value: apdu} }

// ImmediateAction returns an Immediate Action TLV (normal or referenced format).
func ImmediateAction(v []byte) Command { return Command{Tag: TagImmediateAction, Value: v} }

// ErrorAction returns an Error Action TLV; an empty value means "no action".
func ErrorAction(v []byte) Command { return Command{Tag: TagErrorAction, Value: v} }

// ScriptChaining returns a Script Chaining TLV.
func ScriptChaining(v byte) Command { return Command{Tag: TagScriptChaining, Value: []byte{v}} }

// ErrInvalidScript reports a command list that TS 102 226 does not allow.
var ErrInvalidScript = errors.New("expanded: invalid command script")

// EncodeScript builds a command scripting template. It checks the rules of
// TS 102 226 5.2.1: C-APDUs of at least 4 bytes, a Script Chaining TLV only
// as the first Command TLV and with one byte, an Immediate Action of at
// least one byte.
func EncodeScript(coding Coding, cmds []Command) ([]byte, error) {
	if len(cmds) == 0 {
		return nil, fmt.Errorf("%w: no command TLV", ErrInvalidScript)
	}
	var body []byte
	for i, c := range cmds {
		switch c.Tag {
		case TagCAPDU:
			if _, err := ClassifyAPDU(c.Value); err != nil {
				return nil, fmt.Errorf("%w: command %d: %v", ErrInvalidScript, i+1, err)
			}
		case TagImmediateAction:
			if len(c.Value) == 0 {
				return nil, fmt.Errorf("%w: command %d: empty Immediate Action", ErrInvalidScript, i+1)
			}
		case TagErrorAction:
		case TagScriptChaining:
			if i != 0 {
				return nil, fmt.Errorf("%w: Script Chaining must be the first Command TLV", ErrInvalidScript)
			}
			if len(c.Value) != 1 {
				return nil, fmt.Errorf("%w: Script Chaining value must be one byte", ErrInvalidScript)
			}
		default:
			return nil, fmt.Errorf("%w: command %d: tag %02X is not a Command TLV", ErrInvalidScript, i+1, c.Tag)
		}
		body = appendTLV(body, c.Tag, c.Value)
	}
	return wrapTemplate(coding, TagCommandDefinite, TagCommandIndefinite, body), nil
}

// EncodeAPDUs builds a command script made of C-APDUs only.
func EncodeAPDUs(coding Coding, apdus ...[]byte) ([]byte, error) {
	cmds := make([]Command, len(apdus))
	for i, a := range apdus {
		cmds[i] = APDU(a)
	}
	return EncodeScript(coding, cmds)
}

func wrapTemplate(coding Coding, definiteTag, indefiniteTag byte, body []byte) []byte {
	if coding == Definite {
		out := []byte{definiteTag}
		out = appendLength(out, len(body))
		return append(out, body...)
	}
	out := make([]byte, 0, len(body)+4)
	out = append(out, indefiniteTag, 0x80)
	out = append(out, body...)
	return append(out, 0x00, 0x00)
}

// Script is a decoded command scripting template.
type Script struct {
	Coding   Coding
	Commands []Command
}

// ParseScript decodes a command scripting template. It rejects what
// EncodeScript would not build, so it can validate scripts from an API.
func ParseScript(b []byte) (*Script, error) {
	coding, body, err := unwrapTemplate(b, TagCommandDefinite, TagCommandIndefinite)
	if err != nil {
		return nil, err
	}
	s := &Script{Coding: coding}
	for off := 0; off < len(body); {
		tag, val, n, err := readTLV(body[off:])
		if err != nil {
			return nil, fmt.Errorf("expanded: command TLV at offset %d: %w", off, err)
		}
		s.Commands = append(s.Commands, Command{Tag: tag, Value: val})
		off += n
	}
	if _, err := EncodeScript(coding, s.Commands); err != nil {
		return nil, err
	}
	return s, nil
}

// RAPDU is one response APDU: response data and status word.
type RAPDU struct {
	Data []byte
	SW   uint16
}

// Response is a decoded response scripting template.
type Response struct {
	Coding Coding

	// Executed is the "number of executed command TLV objects" ('80'); only
	// the definite form carries it (TS 102 226 table 5.10). HasExecuted is
	// false for the indefinite form (table 5.10a has no count).
	Executed    int
	HasExecuted bool

	RAPDUs []RAPDU

	// At most one of these closes the response (tables 5.12 to 5.16).
	BadFormat           *byte
	ImmediateActionResp *byte
	ScriptChainingResp  *byte
}

// ErrMalformed reports a response scripting template that cannot be decoded.
var ErrMalformed = errors.New("expanded: malformed response")

// ParseResponse decodes a response scripting template ('AB' or 'AF').
// Lengths may use the long forms ('81 xx', '82 xx xx', '83 xx xx xx'); R-APDU
// data may exceed 255 bytes (TS 102 226 5.2.2). The executed count may be
// coded on any number of bytes (SGP.11 Annex E codes it on two).
func ParseResponse(b []byte) (*Response, error) {
	coding, body, err := unwrapTemplate(b, TagResponseDefinite, TagResponseIndefinite)
	if err != nil {
		return nil, err
	}
	r := &Response{Coding: coding}
	closed := false
	for off := 0; off < len(body); {
		tag, val, n, err := readTLV(body[off:])
		if err != nil {
			return nil, fmt.Errorf("%w: TLV at offset %d: %v", ErrMalformed, off, err)
		}
		if closed {
			return nil, fmt.Errorf("%w: data after the closing TLV", ErrMalformed)
		}
		switch tag {
		case TagExecutedCount:
			if coding != Definite {
				return nil, fmt.Errorf("%w: executed count in an indefinite response", ErrMalformed)
			}
			if r.HasExecuted || len(r.RAPDUs) > 0 {
				return nil, fmt.Errorf("%w: executed count must come first, once", ErrMalformed)
			}
			if len(val) == 0 || len(val) > 4 {
				return nil, fmt.Errorf("%w: executed count of %d bytes", ErrMalformed, len(val))
			}
			cnt := 0
			for _, x := range val {
				cnt = cnt<<8 | int(x)
			}
			if cnt > 0xFFFFFF {
				return nil, fmt.Errorf("%w: executed count %d", ErrMalformed, cnt)
			}
			r.Executed, r.HasExecuted = cnt, true
		case TagRAPDU:
			if len(val) < 2 {
				return nil, fmt.Errorf("%w: R-APDU shorter than a status word", ErrMalformed)
			}
			r.RAPDUs = append(r.RAPDUs, RAPDU{
				Data: val[:len(val)-2],
				SW:   uint16(val[len(val)-2])<<8 | uint16(val[len(val)-1]),
			})
		case TagBadFormat, TagImmediateActionResponse, TagScriptChainingResponse:
			if len(val) != 1 {
				return nil, fmt.Errorf("%w: tag %02X with %d value bytes", ErrMalformed, tag, len(val))
			}
			v := val[0]
			switch tag {
			case TagBadFormat:
				r.BadFormat = &v
			case TagImmediateActionResponse:
				r.ImmediateActionResp = &v
			default:
				r.ScriptChainingResp = &v
			}
			closed = true
		default:
			return nil, fmt.Errorf("%w: unknown tag %02X", ErrMalformed, tag)
		}
		off += n
	}
	if coding == Definite && !r.HasExecuted {
		return nil, fmt.Errorf("%w: definite response without the executed count", ErrMalformed)
	}
	return r, nil
}

// EncodeResponse builds a response scripting template; for tests and for
// the replay tools. The definite form carries r.Executed (one byte when it
// fits, as minimal as ISO/IEC 8825-1 integers).
func EncodeResponse(r *Response) []byte {
	var body []byte
	if r.Coding == Definite {
		body = appendTLV(body, TagExecutedCount, minimalUint(r.Executed))
	}
	for _, ra := range r.RAPDUs {
		v := append(append([]byte{}, ra.Data...), byte(ra.SW>>8), byte(ra.SW))
		body = appendTLV(body, TagRAPDU, v)
	}
	switch {
	case r.BadFormat != nil:
		body = appendTLV(body, TagBadFormat, []byte{*r.BadFormat})
	case r.ImmediateActionResp != nil:
		body = appendTLV(body, TagImmediateActionResponse, []byte{*r.ImmediateActionResp})
	case r.ScriptChainingResp != nil:
		body = appendTLV(body, TagScriptChainingResponse, []byte{*r.ScriptChainingResp})
	}
	return wrapTemplate(r.Coding, TagResponseDefinite, TagResponseIndefinite, body)
}

func minimalUint(n int) []byte {
	if n < 0 {
		n = 0
	}
	// ISO/IEC 8825-1 INTEGER: minimal two's complement, so 128..255 need a
	// leading zero byte.
	var out []byte
	for {
		out = append([]byte{byte(n)}, out...)
		n >>= 8
		if n == 0 {
			break
		}
	}
	if out[0]&0x80 != 0 {
		out = append([]byte{0}, out...)
	}
	return out
}

// unwrapTemplate returns the coding and content of a scripting template.
func unwrapTemplate(b []byte, definiteTag, indefiniteTag byte) (Coding, []byte, error) {
	if len(b) < 2 {
		return 0, nil, fmt.Errorf("%w: %d bytes", ErrMalformed, len(b))
	}
	switch b[0] {
	case definiteTag:
		l, n, err := readLength(b[1:])
		if err != nil {
			return 0, nil, fmt.Errorf("%w: template length: %v", ErrMalformed, err)
		}
		if 1+n+l != len(b) {
			return 0, nil, fmt.Errorf("%w: template length %d, %d bytes follow", ErrMalformed, l, len(b)-1-n)
		}
		return Definite, b[1+n:], nil
	case indefiniteTag:
		if b[1] != 0x80 {
			return 0, nil, fmt.Errorf("%w: indefinite template without the '80' length indicator", ErrMalformed)
		}
		if len(b) < 4 || b[len(b)-2] != 0 || b[len(b)-1] != 0 {
			return 0, nil, fmt.Errorf("%w: indefinite template without end of contents '00 00'", ErrMalformed)
		}
		return Indefinite, b[2 : len(b)-2], nil
	}
	return 0, nil, fmt.Errorf("%w: tag %02X, want %02X or %02X", ErrMalformed, b[0], definiteTag, indefiniteTag)
}

// readTLV reads one single-byte-tag TLV. Inside the templates every tag is
// one byte; a two-byte BER tag (low five bits all set) or an end-of-contents
// marker in the middle is an error.
func readTLV(b []byte) (tag byte, val []byte, n int, err error) {
	if len(b) < 2 {
		return 0, nil, 0, errors.New("truncated TLV")
	}
	tag = b[0]
	if tag == 0x00 {
		return 0, nil, 0, errors.New("unexpected end-of-contents")
	}
	if tag&0x1F == 0x1F {
		return 0, nil, 0, fmt.Errorf("multi-byte tag %02X", tag)
	}
	l, ln, err := readLength(b[1:])
	if err != nil {
		return 0, nil, 0, err
	}
	if l > len(b)-1-ln {
		return 0, nil, 0, fmt.Errorf("length %d exceeds the %d bytes left", l, len(b)-1-ln)
	}
	return tag, b[1+ln : 1+ln+l], 1 + ln + l, nil
}

// readLength reads a BER / COMPREHENSION-TLV length (TS 101 220 7.1.2):
// '00'-'7F', '81 xx', '82 xx xx', '83 xx xx xx'. The indefinite marker '80'
// is not a length here.
func readLength(b []byte) (int, int, error) {
	if len(b) == 0 {
		return 0, 0, errors.New("length missing")
	}
	first := b[0]
	if first < 0x80 {
		return int(first), 1, nil
	}
	k := int(first & 0x7F)
	if k == 0 || k > 3 {
		return 0, 0, fmt.Errorf("unsupported length byte %02X", first)
	}
	if len(b) < 1+k {
		return 0, 0, errors.New("truncated length")
	}
	l := 0
	for _, x := range b[1 : 1+k] {
		l = l<<8 | int(x)
	}
	return l, 1 + k, nil
}

// appendLength appends a minimal definite length.
func appendLength(b []byte, l int) []byte {
	switch {
	case l < 0x80:
		return append(b, byte(l))
	case l <= 0xFF:
		return append(b, 0x81, byte(l))
	case l <= 0xFFFF:
		return append(b, 0x82, byte(l>>8), byte(l))
	default:
		return append(b, 0x83, byte(l>>16), byte(l>>8), byte(l))
	}
}

func appendTLV(b []byte, tag byte, v []byte) []byte {
	b = append(b, tag)
	b = appendLength(b, len(v))
	return append(b, v...)
}
