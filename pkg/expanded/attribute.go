package expanded

import (
	"errors"
	"fmt"
)

// APDUCase is the ISO/IEC 7816-3 case of a C-APDU.
type APDUCase int

const (
	Case1 APDUCase = 1 // no data, no Le
	Case2 APDUCase = 2 // Le only
	Case3 APDUCase = 3 // data, no Le
	Case4 APDUCase = 4 // data and Le
)

// ExpectsData reports whether the C-APDU carries an Le (cases 2 and 4).
func (c APDUCase) ExpectsData() bool { return c == Case2 || c == Case4 }

// ClassifyAPDU returns the case of a short or extended C-APDU and rejects a
// C-APDU whose length does not match its Lc/Le (TS 102 226 5.2.2 treats a
// C-APDU TLV shorter than 4 bytes as wrong format).
func ClassifyAPDU(a []byte) (APDUCase, error) {
	switch {
	case len(a) < 4:
		return 0, fmt.Errorf("C-APDU of %d bytes (minimum 4)", len(a))
	case len(a) == 4:
		return Case1, nil
	case len(a) == 5:
		return Case2, nil
	}
	if a[4] != 0 { // short Lc
		lc := int(a[4])
		switch len(a) {
		case 5 + lc:
			return Case3, nil
		case 5 + lc + 1:
			return Case4, nil
		}
		return 0, fmt.Errorf("C-APDU of %d bytes does not match Lc %d", len(a), lc)
	}
	// Extended length: '00' then 2-byte Le (case 2E) or 2-byte Lc.
	if len(a) == 7 {
		return Case2, nil
	}
	if len(a) < 7 {
		return 0, fmt.Errorf("C-APDU of %d bytes with an extended length marker", len(a))
	}
	lc := int(a[5])<<8 | int(a[6])
	switch len(a) {
	case 7 + lc:
		return Case3, nil
	case 7 + lc + 2:
		return Case4, nil
	}
	return 0, fmt.Errorf("C-APDU of %d bytes does not match extended Lc %d", len(a), lc)
}

// Result is the outcome of one C-APDU of a command script.
type Result struct {
	Index    int // position of the C-APDU among the script's C-APDUs, from 0
	APDU     []byte
	Executed bool
	// Response is the R-APDU attributed to this C-APDU. It is nil for an
	// executed case 1/3 C-APDU of a definite response that was not the last
	// executed one (TS 102 226 table 5.10 leaves those out).
	Response *RAPDU
}

// Outcome is a response attributed to the script that produced it.
type Outcome struct {
	Results []Result
	// ExecutedCommands is the number of executed Command TLV objects,
	// counted from the response (definite) or derived (indefinite).
	ExecutedCommands int
	// Last is the R-APDU of the last executed C-APDU, if the card sent one.
	Last *RAPDU
	// BadFormat, ImmediateActionResp, ScriptChainingResp: copied from the
	// response.
	BadFormat           *byte
	ImmediateActionResp *byte
	ScriptChainingResp  *byte
}

// OK reports whether every C-APDU ran and none ended with an error status
// word. A status word counts as success when it is 9000, 61xx (more data),
// 9Fxx/91xx (proactive/more data indications) or a warning 62xx/63xx other
// than '62 F1' (truncated response, which stops the script).
func (o *Outcome) OK() bool {
	if o.BadFormat != nil || o.ImmediateActionResp != nil || o.ScriptChainingResp != nil {
		return false
	}
	for _, r := range o.Results {
		if !r.Executed {
			return false
		}
		if r.Response != nil && !SWSuccess(r.Response.SW) {
			return false
		}
	}
	return o.Last == nil || SWSuccess(o.Last.SW)
}

// SWSuccess classifies a status word as a successful execution.
func SWSuccess(sw uint16) bool {
	switch sw >> 8 {
	case 0x90:
		return sw == 0x9000
	case 0x61, 0x91, 0x9F:
		return true
	case 0x62, 0x63:
		return sw != 0x62F1
	}
	return false
}

// ErrMismatch reports a response that does not fit the script it answers.
var ErrMismatch = errors.New("expanded: response does not match the script")

// Attribute maps the R-APDUs of a response to the C-APDUs of the script
// that produced it, following TS 102 226 5.2.2:
//
//   - indefinite form (table 5.10a): one R-APDU for every executed C-APDU, in
//     order, and no executed count;
//   - definite form (table 5.10): the executed count ('80') counts Command
//     TLV objects of every kind, including a malformed one; R-APDUs are
//     present only for executed case 2/4 C-APDUs, plus the last executed
//     C-APDU of any case (once, if it is itself case 2/4). A Bad format TLV
//     replaces that last R-APDU.
//
// The response must use the coding of the script (5.2.2).
func Attribute(script *Script, resp *Response) (*Outcome, error) {
	if script.Coding != resp.Coding {
		return nil, fmt.Errorf("%w: %s script answered with a %s response", ErrMismatch, script.Coding, resp.Coding)
	}
	out := &Outcome{
		BadFormat:           resp.BadFormat,
		ImmediateActionResp: resp.ImmediateActionResp,
		ScriptChainingResp:  resp.ScriptChainingResp,
	}
	type capdu struct {
		cmdIndex int
		apdu     []byte
		kind     APDUCase
	}
	var capdus []capdu
	for i, c := range script.Commands {
		if c.Tag != TagCAPDU {
			continue
		}
		k, err := ClassifyAPDU(c.Value)
		if err != nil {
			return nil, err
		}
		capdus = append(capdus, capdu{cmdIndex: i, apdu: c.Value, kind: k})
	}
	out.Results = make([]Result, len(capdus))
	for i, c := range capdus {
		out.Results[i] = Result{Index: i, APDU: c.apdu}
	}

	if resp.Coding == Indefinite {
		if len(resp.RAPDUs) > len(capdus) {
			return nil, fmt.Errorf("%w: %d R-APDUs for %d C-APDUs", ErrMismatch, len(resp.RAPDUs), len(capdus))
		}
		for i := range resp.RAPDUs {
			ra := resp.RAPDUs[i]
			out.Results[i].Executed = true
			out.Results[i].Response = &ra
			out.Last = &ra
		}
		// Executed Command TLVs: everything up to the last executed C-APDU,
		// plus the malformed TLV when there is a Bad format.
		if n := len(resp.RAPDUs); n > 0 {
			out.ExecutedCommands = capdus[n-1].cmdIndex + 1
		}
		if resp.BadFormat != nil {
			out.ExecutedCommands++
		}
		return out, nil
	}

	// Definite form.
	executed := resp.Executed
	if executed > len(script.Commands) {
		return nil, fmt.Errorf("%w: %d executed Command TLVs, the script has %d", ErrMismatch, executed, len(script.Commands))
	}
	out.ExecutedCommands = executed
	lastExec := -1
	for i, c := range capdus {
		if c.cmdIndex < executed {
			out.Results[i].Executed = true
			lastExec = i
		}
	}
	if resp.BadFormat != nil && lastExec >= 0 && capdus[lastExec].cmdIndex == executed-1 {
		// The counted malformed object is that C-APDU itself: the card did
		// not run it.
		out.Results[lastExec].Executed = false
		lastExec--
		for lastExec >= 0 && !out.Results[lastExec].Executed {
			lastExec--
		}
	}
	// Which executed C-APDUs carry an R-APDU, in order.
	var want []int
	for i := 0; i <= lastExec; i++ {
		if !out.Results[i].Executed {
			continue
		}
		last := i == lastExec && resp.BadFormat == nil
		if capdus[i].kind.ExpectsData() || last {
			want = append(want, i)
		}
	}
	if len(resp.RAPDUs) != len(want) {
		return nil, fmt.Errorf("%w: %d R-APDUs, %d expected for %d executed Command TLVs", ErrMismatch, len(resp.RAPDUs), len(want), executed)
	}
	for j, i := range want {
		ra := resp.RAPDUs[j]
		out.Results[i].Response = &ra
		out.Last = &ra
	}
	if lastExec >= 0 && out.Results[lastExec].Response != nil {
		out.Last = out.Results[lastExec].Response
	}
	return out, nil
}
