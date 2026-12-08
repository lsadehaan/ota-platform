// Package rfm turns simple templates into SIM Remote File Management
// scripts in the ETSI TS 102 226 compact format: a plain concatenation of
// C-APDUs with no TLV wrapping.
//
// The scripts target the USIM RFM applications (TAR B00010-B0001F), which
// start in ADF.USIM, so every script selects its EF by file ID directly:
//
//	00 A4 00 0C 02 <fid>          SELECT, no response data
//	00 D6 <off> <Lc> <data>       UPDATE BINARY
//	00 B0 <off> <Le>              READ BINARY
//
// The card answers with the number of commands it ran and the response data
// and status word of the last one only (TS 102 226 5.1.2), which is why each
// script ends with the command whose answer matters.
package rfm

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
)

// Param describes one input of a template.
type Param struct {
	Name     string   `json:"name"`
	Label    string   `json:"label"`
	Type     string   `json:"type"` // "plmn_list", "text", "int", "hex", "fid"
	Required bool     `json:"required"`
	Help     string   `json:"help,omitempty"`
	Default  any      `json:"default,omitempty"`
	Min      *int     `json:"min,omitempty"`
	Max      *int     `json:"max,omitempty"`
	Options  []Option `json:"options,omitempty"` // for selects (e.g. fid choices)
}

// Option is one choice of a select-type Param.
type Option struct {
	Value string `json:"value"`
	Label string `json:"label"`
}

// Template is a script recipe a user fills in.
type Template struct {
	ID          string  `json:"id"`
	Name        string  `json:"name"`
	Category    string  `json:"category"` // "rfm" | "ram"
	Available   bool    `json:"available"`
	Description string  `json:"description"`
	Params      []Param `json:"params"`
}

// File is an elementary file in ADF.USIM that the templates can address.
type File struct {
	FID         string `json:"fid"` // lowercase hex
	Name        string `json:"name"`
	DF          string `json:"df"`
	Structure   string `json:"structure"` // "transparent"
	Size        int    `json:"size"`
	Description string `json:"description"`
}

// APDU is one command of a built script.
type APDU struct {
	Hex         string `json:"apdu_hex"`
	Description string `json:"description"`
}

// Build is a script built from a template.
type Build struct {
	TemplateID     string `json:"template_id"`
	Summary        string `json:"summary"`
	Script         []byte `json:"-"`
	ScriptHex      string `json:"script_hex"` // lowercase
	APDUs          []APDU `json:"apdus"`
	ExpectResponse bool   `json:"expect_response"`
}

var (
	// ErrUnknownTemplate is returned for a template ID that does not exist.
	ErrUnknownTemplate = errors.New("rfm: unknown template")
	// ErrUnavailable is returned for a template that is listed but not built yet.
	ErrUnavailable = errors.New("rfm: template not available yet")
)

// ParamError reports a template input that is missing or wrong. Msg is a
// plain sentence about the value; Error() puts the field's label in front.
// BuildScript returns it as *ParamError.
type ParamError struct{ Param, Msg string }

func (e ParamError) Error() string {
	label := e.Param
	if l, ok := paramLabels[e.Param]; ok {
		label = l
	}
	return label + ": " + e.Msg
}

func perr(param, format string, a ...any) error {
	return &ParamError{Param: param, Msg: fmt.Sprintf(format, a...)}
}

// Limits.
const (
	maxPLMNs   = 4   // EF.FPLMN on the lab card: 12 bytes, 3 per network
	spnNameLen = 16  // EF.SPN bytes 2-17
	maxBytes   = 100 // data per UPDATE/READ BINARY; keeps the script in one or two SMS
)

type fileInfo struct {
	File
	short    string // option label suffix
	readOnly bool   // the update template refuses it
}

// Sizes are the lab card's (onomondo-uicc, FCP tag 80); EF.SPN is not on the
// lab card yet and has the TS 31.102 size.
var knownFiles = []fileInfo{
	{File{"6f7b", "EF.FPLMN", "ADF.USIM", "transparent", 12, "Forbidden networks: up to 4 networks the phone will not try to register on, 3 bytes each, unused entries FF FF FF."}, "forbidden networks", false},
	{File{"6f46", "EF.SPN", "ADF.USIM", "transparent", 17, "Service provider name: 1 display setting byte, then the name shown on the phone (16 bytes, FF padded). Not present on every card."}, "network name on the phone", false},
	{File{"6f07", "EF.IMSI", "ADF.USIM", "transparent", 9, "Subscriber identity (IMSI): length byte, then the digits. Read only with these templates."}, "subscriber identity", true},
	{File{"6fad", "EF.AD", "ADF.USIM", "transparent", 4, "Administrative data: operation mode, and the number of MNC digits in the IMSI (byte 4)."}, "administrative data", false},
	{File{"6f31", "EF.HPPLMN", "ADF.USIM", "transparent", 1, "Interval between searches for the home network while roaming."}, "home network search interval", false},
	{File{"6f38", "EF.UST", "ADF.USIM", "transparent", 15, "USIM service table: one bit per service the card offers."}, "service table", false},
	{File{"6f78", "EF.ACC", "ADF.USIM", "transparent", 2, "Access control class of the subscriber."}, "access control class", false},
	{File{"6f7e", "EF.LOCI", "ADF.USIM", "transparent", 11, "Last location: temporary identity (TMSI), location area and update status."}, "last location", false},
	{File{"6f73", "EF.PSLOCI", "ADF.USIM", "transparent", 14, "Last packet data location: P-TMSI, its signature, routing area and update status."}, "last packet data location", false},
	{File{"6f5b", "EF.START-HFN", "ADF.USIM", "transparent", 6, "Start values for ciphering and integrity protection (circuit and packet domains)."}, "security start values", false},
	{File{"6f5c", "EF.THRESHOLD", "ADF.USIM", "transparent", 3, "Highest start value before the phone must get new keys."}, "start value limit", false},
}

func lookupFile(fid string) (fileInfo, bool) {
	for _, f := range knownFiles {
		if f.FID == fid {
			return f, true
		}
	}
	return fileInfo{}, false
}

// Files lists the EFs the templates know.
func Files() []File {
	out := make([]File, len(knownFiles))
	for i, f := range knownFiles {
		out[i] = f.File
	}
	return out
}

func fidOptions(includeReadOnly bool) []Option {
	var opts []Option
	for _, f := range knownFiles {
		if f.readOnly && !includeReadOnly {
			continue
		}
		opts = append(opts, Option{
			Value: f.FID,
			Label: fmt.Sprintf("%s (%s), %s", f.Name, strings.ToUpper(f.FID), f.short),
		})
	}
	return opts
}

func intp(n int) *int { return &n }

var paramLabels = map[string]string{
	"plmns":             "Forbidden networks",
	"name":              "Network name",
	"display_condition": "Display setting",
	"fid":               "File",
	"offset":            "Offset",
	"data":              "Data",
	"length":            "Length",
}

// Templates lists all templates, the planned ones included.
func Templates() []Template {
	return []Template{
		{
			ID:          "rfm_update_fplmn",
			Name:        "Set forbidden networks (EF.FPLMN)",
			Category:    "rfm",
			Available:   true,
			Description: "Replace the list of forbidden networks on the SIM. The phone will not try to register on these networks. Up to 4 networks; the rest of the list is cleared.",
			Params: []Param{{
				Name: "plmns", Label: paramLabels["plmns"], Type: "plmn_list", Required: true,
				Help: "1 to 4 networks, each as MCC + MNC: 5 or 6 digits, e.g. 00102 or 001-02.",
				Min:  intp(1), Max: intp(maxPLMNs),
			}},
		},
		{
			ID:          "rfm_update_spn",
			Name:        "Set the network name shown on the phone (EF.SPN)",
			Category:    "rfm",
			Available:   true,
			Description: "Set the service provider name the phone shows, and when it shows it. The card must already have EF.SPN; a card without it answers 6A82 (file not found).",
			Params: []Param{
				{
					Name: "name", Label: paramLabels["name"], Type: "text", Required: true,
					Help: "1 to 16 characters: letters, digits, spaces and common punctuation from the GSM character set.",
					Min:  intp(1), Max: intp(spnNameLen),
				},
				{
					Name: "display_condition", Label: paramLabels["display_condition"], Type: "int",
					Help:    "0 to 255, normally 1. Bit 1 set: also show the registered network name at home. Bit 2 set: hide this name when roaming.",
					Default: 1, Min: intp(0), Max: intp(255),
				},
			},
		},
		{
			ID:          "rfm_update_file",
			Name:        "Write bytes to a file",
			Category:    "rfm",
			Available:   true,
			Description: "Write bytes into a file of the USIM application, starting at an offset. The file keeps its size, so the bytes must fit.",
			Params: []Param{
				{
					Name: "fid", Label: paramLabels["fid"], Type: "fid", Required: true,
					Help:    "The file to write to.",
					Options: fidOptions(false),
				},
				{
					Name: "offset", Label: paramLabels["offset"], Type: "int",
					Help:    "Position of the first byte to write, counted from 0.",
					Default: 0, Min: intp(0),
				},
				{
					Name: "data", Label: paramLabels["data"], Type: "hex", Required: true,
					Help: "The bytes to write, as hex, e.g. 01ff. 1 to 100 bytes.",
					Min:  intp(1), Max: intp(maxBytes),
				},
			},
		},
		{
			ID:          "rfm_read_file",
			Name:        "Read a file",
			Category:    "rfm",
			Available:   true,
			Description: "Read bytes from a file of the USIM application. The bytes and the card's status word come back in the card's answer.",
			Params: []Param{
				{
					Name: "fid", Label: paramLabels["fid"], Type: "fid", Required: true,
					Help:    "The file to read.",
					Options: fidOptions(true),
				},
				{
					Name: "offset", Label: paramLabels["offset"], Type: "int",
					Help:    "Position of the first byte to read, counted from 0.",
					Default: 0, Min: intp(0),
				},
				{
					Name: "length", Label: paramLabels["length"], Type: "int",
					Help: "Number of bytes to read, 1 to 100. Leave empty to read to the end of the file.",
					Min:  intp(1), Max: intp(maxBytes),
				},
			},
		},
		{
			ID:          "ram_install_applet",
			Name:        "Install an applet",
			Category:    "ram",
			Description: "Planned: install a Java Card applet from a CAP file (Remote Applet Management). Not available yet.",
			Params:      []Param{},
		},
		{
			ID:          "ram_delete_applet",
			Name:        "Delete an applet",
			Category:    "ram",
			Description: "Planned: delete an applet (Remote Applet Management). Not available yet.",
			Params:      []Param{},
		},
	}
}

// BuildScript builds the script for template id from params as decoded by
// encoding/json (numbers float64, lists []any; integers may also be given as
// strings). Errors: ErrUnknownTemplate, ErrUnavailable (both wrapped; test
// with errors.Is) or *ParamError.
func BuildScript(id string, params map[string]any) (*Build, error) {
	var tmpl *Template
	for _, t := range Templates() {
		if t.ID == id {
			tmpl = &t
			break
		}
	}
	if tmpl == nil {
		return nil, fmt.Errorf("%w: %q", ErrUnknownTemplate, id)
	}
	if !tmpl.Available {
		return nil, fmt.Errorf("%w: %s", ErrUnavailable, tmpl.Name)
	}
	for name := range params {
		known := false
		for _, p := range tmpl.Params {
			known = known || p.Name == name
		}
		if !known {
			return nil, perr(name, "This template has no such field.")
		}
	}

	var b *builder
	var err error
	switch id {
	case "rfm_update_fplmn":
		b, err = buildFPLMN(params)
	case "rfm_update_spn":
		b, err = buildSPN(params)
	case "rfm_update_file":
		b, err = buildUpdateFile(params)
	case "rfm_read_file":
		b, err = buildReadFile(params)
	default:
		return nil, fmt.Errorf("%w: %q", ErrUnknownTemplate, id)
	}
	if err != nil {
		return nil, err
	}
	return b.build(id), nil
}

// ---- script assembly ----

type builder struct {
	summary string
	script  []byte
	apdus   []APDU
}

func (b *builder) add(apdu []byte, desc string) {
	b.script = append(b.script, apdu...)
	b.apdus = append(b.apdus, APDU{Hex: hex.EncodeToString(apdu), Description: desc})
}

func (b *builder) selectEF(f fileInfo) {
	fid, _ := hex.DecodeString(f.FID)
	b.add(append([]byte{0x00, 0xA4, 0x00, 0x0C, 0x02}, fid...),
		fmt.Sprintf("Select %s (%s)", f.Name, strings.ToUpper(f.FID)))
}

func (b *builder) updateBinary(offset int, data []byte) {
	apdu := append([]byte{0x00, 0xD6, byte(offset >> 8), byte(offset), byte(len(data))}, data...)
	b.add(apdu, fmt.Sprintf("Write %s at offset %d", plural(len(data), "byte"), offset))
}

func (b *builder) readBinary(offset, length int) {
	b.add([]byte{0x00, 0xB0, byte(offset >> 8), byte(offset), byte(length)},
		fmt.Sprintf("Read %s from offset %d", plural(length, "byte"), offset))
}

func (b *builder) build(id string) *Build {
	return &Build{
		TemplateID:     id,
		Summary:        b.summary,
		Script:         b.script,
		ScriptHex:      hex.EncodeToString(b.script),
		APDUs:          b.apdus,
		ExpectResponse: true,
	}
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}

func joinAnd(items []string) string {
	if len(items) <= 1 {
		return strings.Join(items, "")
	}
	return strings.Join(items[:len(items)-1], ", ") + " and " + items[len(items)-1]
}

// ---- templates ----

func buildFPLMN(params map[string]any) (*builder, error) {
	raw, ok := present(params, "plmns")
	if !ok {
		return nil, perr("plmns", "Enter at least one network.")
	}
	var entries []string
	switch v := raw.(type) {
	case []any:
		for _, e := range v {
			s, isStr := e.(string)
			if !isStr {
				return nil, perr("plmns", "Give each network as text, e.g. \"00102\".")
			}
			entries = append(entries, s)
		}
	case []string:
		entries = v
	case string:
		entries = strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ';' || r == '\n' })
	default:
		return nil, perr("plmns", "Give a list of networks, e.g. [\"00102\"].")
	}
	if len(entries) == 0 {
		return nil, perr("plmns", "Enter at least one network.")
	}
	if len(entries) > maxPLMNs {
		return nil, perr("plmns", "Enter at most %d networks (got %d).", maxPLMNs, len(entries))
	}
	data := make([]byte, 0, 3*maxPLMNs)
	var names []string
	seen := map[string]bool{}
	for _, e := range entries {
		mcc, mnc, ok := parsePLMN(e)
		if !ok {
			return nil, perr("plmns", "%q is not a network code. Use MCC + MNC, 5 or 6 digits, e.g. 00102 or 001-02.", strings.TrimSpace(e))
		}
		name := mcc + "-" + mnc
		if seen[name] {
			return nil, perr("plmns", "%s is in the list twice.", name)
		}
		seen[name] = true
		names = append(names, name)
		data = append(data, encodePLMN(mcc, mnc)...)
	}
	for len(data) < 3*maxPLMNs {
		data = append(data, 0xFF)
	}
	f, _ := lookupFile("6f7b")
	b := &builder{summary: "Set the forbidden networks to " + joinAnd(names) + "."}
	b.selectEF(f)
	b.updateBinary(0, data)
	return b, nil
}

// parsePLMN accepts "00102", "310410", "001-02", "001 02", "310-410".
func parsePLMN(s string) (mcc, mnc string, ok bool) {
	s = strings.TrimSpace(s)
	if strings.ContainsAny(s, "- ") {
		parts := strings.FieldsFunc(s, func(r rune) bool { return r == '-' || r == ' ' })
		if len(parts) != 2 {
			return "", "", false
		}
		mcc, mnc = parts[0], parts[1]
	} else {
		if len(s) != 5 && len(s) != 6 {
			return "", "", false
		}
		mcc, mnc = s[:3], s[3:]
	}
	if len(mcc) != 3 || (len(mnc) != 2 && len(mnc) != 3) || !allDigits(mcc) || !allDigits(mnc) {
		return "", "", false
	}
	return mcc, mnc, true
}

func allDigits(s string) bool {
	for _, c := range []byte(s) {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// encodePLMN gives the 3-byte BCD form of TS 24.008 10.5.1.3:
// MCC2 MCC1 | MNC3 MCC3 | MNC2 MNC1, MNC3 = F for a 2-digit MNC.
func encodePLMN(mcc, mnc string) []byte {
	d := func(c byte) byte { return c - '0' }
	mnc3 := byte(0x0F)
	if len(mnc) == 3 {
		mnc3 = d(mnc[2])
	}
	return []byte{
		d(mcc[1])<<4 | d(mcc[0]),
		mnc3<<4 | d(mcc[2]),
		d(mnc[1])<<4 | d(mnc[0]),
	}
}

func buildSPN(params map[string]any) (*builder, error) {
	name, ok, err := stringParam(params, "name")
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, perr("name", "Enter a name.")
	}
	runes := []rune(name)
	if len(runes) > spnNameLen {
		return nil, perr("name", "Use at most %d characters (got %d).", spnNameLen, len(runes))
	}
	cond, ok, err := intParam(params, "display_condition")
	if err != nil {
		return nil, err
	}
	if !ok {
		cond = 1
	}
	if cond < 0 || cond > 255 {
		return nil, perr("display_condition", "Enter a number from 0 to 255.")
	}
	data := make([]byte, 0, 1+spnNameLen)
	data = append(data, byte(cond))
	for _, r := range runes {
		c, ok := gsm7Code[r]
		if !ok {
			return nil, perr("name", "The character %q cannot be stored. Use letters, digits, spaces and common punctuation from the GSM character set.", string(r))
		}
		data = append(data, c)
	}
	for len(data) < 1+spnNameLen {
		data = append(data, 0xFF)
	}
	f, _ := lookupFile("6f46")
	b := &builder{summary: fmt.Sprintf("Set the network name shown on the phone to %q (display setting %d).", name, cond)}
	b.selectEF(f)
	b.updateBinary(0, data)
	return b, nil
}

// gsm7Table is the GSM 7-bit default alphabet (TS 23.038 6.2.1) in code
// order; NUL marks LF, CR and the escape code, which a name may not use.
// Characters of the extension table ([ ] { } \ ^ ~ | and the euro sign)
// need two bytes and are not accepted.
const gsm7Table = "@£$¥èéùìòÇ\x00Øø\x00Åå" +
	"Δ_ΦΓΛΩΠΨΣΘΞ\x00ÆæßÉ" +
	" !\"#¤%&'()*+,-./" +
	"0123456789:;<=>?" +
	"¡ABCDEFGHIJKLMNO" +
	"PQRSTUVWXYZÄÖÑÜ§" +
	"¿abcdefghijklmno" +
	"pqrstuvwxyzäöñüà"

var gsm7Code = func() map[rune]byte {
	m := make(map[rune]byte, 128)
	i := 0
	for _, r := range gsm7Table {
		if r != 0 {
			m[r] = byte(i)
		}
		i++
	}
	if i != 128 {
		panic("rfm: GSM 7-bit table has " + strconv.Itoa(i) + " entries")
	}
	return m
}()

func buildUpdateFile(params map[string]any) (*builder, error) {
	f, err := fileParam(params)
	if err != nil {
		return nil, err
	}
	if f.readOnly {
		return nil, perr("fid", "%s (%s) can only be read with these templates.", f.Name, strings.ToUpper(f.FID))
	}
	offset, err := offsetParam(params, f)
	if err != nil {
		return nil, err
	}
	s, ok, err := stringParam(params, "data")
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, perr("data", "Enter the bytes to write, as hex.")
	}
	s = strings.Join(strings.Fields(s), "")
	if len(s)%2 != 0 {
		return nil, perr("data", "Enter whole bytes: an even number of hex digits, e.g. 01ff.")
	}
	data, err := hex.DecodeString(s)
	if err != nil {
		return nil, perr("data", "Use hex digits only (0-9, a-f).")
	}
	if len(data) > maxBytes {
		return nil, perr("data", "Enter at most %d bytes (got %d).", maxBytes, len(data))
	}
	if offset+len(data) > f.Size {
		return nil, perr("data", "%s at offset %d do not fit in %s, which is %s.",
			plural(len(data), "byte"), offset, f.Name, plural(f.Size, "byte"))
	}
	b := &builder{summary: fmt.Sprintf("Write %s (%s) to %s at offset %d.",
		plural(len(data), "byte"), hex.EncodeToString(data), f.Name, offset)}
	b.selectEF(f)
	b.updateBinary(offset, data)
	return b, nil
}

func buildReadFile(params map[string]any) (*builder, error) {
	f, err := fileParam(params)
	if err != nil {
		return nil, err
	}
	offset, err := offsetParam(params, f)
	if err != nil {
		return nil, err
	}
	length, ok, err := intParam(params, "length")
	if err != nil {
		return nil, err
	}
	if !ok {
		length = min(f.Size-offset, maxBytes)
	}
	if length < 1 || length > maxBytes {
		return nil, perr("length", "Enter a length from 1 to %d.", maxBytes)
	}
	if offset+length > f.Size {
		return nil, perr("length", "Reading %s from offset %d goes past the end of %s, which is %s.",
			plural(length, "byte"), offset, f.Name, plural(f.Size, "byte"))
	}
	b := &builder{summary: fmt.Sprintf("Read %s of %s from offset %d.", plural(length, "byte"), f.Name, offset)}
	b.selectEF(f)
	b.readBinary(offset, length)
	return b, nil
}

// ---- parameter decoding ----

// present returns the value of name, treating a missing key, null and an
// empty or blank string as not given.
func present(params map[string]any, name string) (any, bool) {
	v, ok := params[name]
	if !ok || v == nil {
		return nil, false
	}
	if s, isStr := v.(string); isStr && strings.TrimSpace(s) == "" {
		return nil, false
	}
	return v, true
}

func stringParam(params map[string]any, name string) (string, bool, error) {
	v, ok := present(params, name)
	if !ok {
		return "", false, nil
	}
	s, isStr := v.(string)
	if !isStr {
		return "", false, perr(name, "Enter text.")
	}
	return s, true, nil
}

func intParam(params map[string]any, name string) (int, bool, error) {
	v, ok := present(params, name)
	if !ok {
		return 0, false, nil
	}
	notInt := perr(name, "Enter a whole number.")
	switch n := v.(type) {
	case float64:
		if n != math.Trunc(n) || math.Abs(n) > 1<<31 {
			return 0, false, notInt
		}
		return int(n), true, nil
	case int:
		return n, true, nil
	case int64:
		if n > 1<<31 || n < -(1<<31) {
			return 0, false, notInt
		}
		return int(n), true, nil
	case json.Number:
		i, err := strconv.Atoi(string(n))
		if err != nil {
			return 0, false, notInt
		}
		return i, true, nil
	case string:
		i, err := strconv.Atoi(strings.TrimSpace(n))
		if err != nil {
			return 0, false, notInt
		}
		return i, true, nil
	}
	return 0, false, notInt
}

func fileParam(params map[string]any) (fileInfo, error) {
	s, ok, err := stringParam(params, "fid")
	if err != nil {
		return fileInfo{}, err
	}
	if !ok {
		return fileInfo{}, perr("fid", "Choose a file.")
	}
	fid := strings.ToLower(strings.Join(strings.Fields(s), ""))
	if _, err := hex.DecodeString(fid); err != nil || len(fid) != 4 {
		return fileInfo{}, perr("fid", "Give the file ID as 4 hex digits, e.g. 6F7B.")
	}
	f, ok := lookupFile(fid)
	if !ok {
		return fileInfo{}, perr("fid", "%s is not one of the files these templates know. Choose one from the list.", strings.ToUpper(fid))
	}
	return f, nil
}

func offsetParam(params map[string]any, f fileInfo) (int, error) {
	offset, ok, err := intParam(params, "offset")
	if err != nil {
		return 0, err
	}
	if !ok {
		return 0, nil
	}
	if offset < 0 {
		return 0, perr("offset", "Enter 0 or more.")
	}
	if offset >= f.Size {
		return 0, perr("offset", "Offset %d is past the end of %s, which is %s.", offset, f.Name, plural(f.Size, "byte"))
	}
	return offset, nil
}
