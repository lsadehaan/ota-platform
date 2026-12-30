// Package persofile reads SIM personalisation output files: the "OUT" files
// card vendors return with a batch (a header, an input variable section, a
// var_Out list of variable names, then one line per card), and CSV files with
// a header row (pySim's card data format and similar).
//
// Parsing is driven by the variable names, never by column positions. Names
// are matched to fields by built-in aliases (see Aliases) and an optional
// user mapping. Key values may be encrypted under a transport key, which the
// user supplies at import time. The result holds the cards, the file's
// header, and every problem found (errors and warnings per line), so a dry
// run can show them all before anything is written.
//
// Only public descriptions of these formats were used: pySim's csv-format
// and card_key_provider, and the layout of publicly described vendor OUT files.
package persofile

import (
	"bufio"
	"bytes"
	"crypto/subtle"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Limits. A batch file holds a few thousand cards; these stop a hostile or
// broken upload from exhausting memory.
const (
	MaxFileSize   = 64 << 20
	MaxLineLength = 64 << 10
	MaxRecords    = 1_000_000
	MaxColumns    = 512
	MaxIssues     = 1000 // listed, of errors and of warnings
)

// Format of the file.
const (
	FormatOUT = "out"
	FormatCSV = "csv"
)

// Severity of an issue.
const (
	SevError   = "error"
	SevWarning = "warning"
)

// KV is one header line.
type KV struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// Issue is one problem. Messages name fields and lines, never key values.
type Issue struct {
	Line     int    `json:"line,omitempty"` // 1-based line in the file; 0: the whole file
	Severity string `json:"severity"`
	Field    string `json:"field,omitempty"`
	Message  string `json:"message"`
}

func (i Issue) String() string {
	loc := "file"
	if i.Line > 0 {
		loc = "line " + strconv.Itoa(i.Line)
	}
	if i.Field != "" {
		loc += " " + i.Field
	}
	return fmt.Sprintf("%s: %s: %s", i.Severity, loc, i.Message)
}

// Variable is one column and what it was mapped to.
type Variable struct {
	Name      string `json:"name"`            // as in the file
	Field     string `json:"field,omitempty"` // canonical field; empty if unmapped
	Mapped    bool   `json:"mapped"`
	Encrypted bool   `json:"encrypted,omitempty"` // decrypted with a transport key
	field     Field
	tk        *TransportKey
}

// KeySet is one OTA key set (TS 102 225): KIc, KID and KIK of a key version.
type KeySet struct {
	KVN int    `json:"kvn"`
	KIc Secret `json:"kic,omitempty"`
	KID Secret `json:"kid,omitempty"`
	KIK Secret `json:"kik,omitempty"`
	// Key file attributes, when the file gives them.
	KIcAlg  string   `json:"kic_alg,omitempty"` // aes, 3des, des
	KIDAlg  string   `json:"kid_alg,omitempty"`
	KeyLen  int      `json:"key_len,omitempty"`
	TARs    []string `json:"tars,omitempty"` // 6 hex digits each, lower case
	SPI     string   `json:"spi,omitempty"`  // 4 hex digits
	Counter *uint64  `json:"counter,omitempty"`
}

// PSKKey is one SCP81 key set (GlobalPlatform Amendment B): the TLS PSK, the
// DEK and, if the file has it, the PSK identity.
type PSKKey struct {
	KVN      int    `json:"kvn"`
	PSK      Secret `json:"psk,omitempty"`
	DEK      Secret `json:"dek,omitempty"`
	Identity string `json:"identity,omitempty"` // hex
}

// Record is one card.
type Record struct {
	Line   int     `json:"line"`
	ICCID  string  `json:"iccid"`
	IMSI   string  `json:"imsi,omitempty"`
	MSISDN string  `json:"msisdn,omitempty"`
	Ki     Secret  `json:"ki,omitempty"`
	OPc    Secret  `json:"opc,omitempty"`
	OP     Secret  `json:"op,omitempty"`
	SQN    *uint64 `json:"sqn,omitempty"`

	PIN1 SecretText `json:"pin1,omitempty"`
	PUK1 SecretText `json:"puk1,omitempty"`
	PIN2 SecretText `json:"pin2,omitempty"`
	PUK2 SecretText `json:"puk2,omitempty"`
	ADM1 SecretText `json:"adm1,omitempty"`
	ADM2 SecretText `json:"adm2,omitempty"`
	ACC  string     `json:"acc,omitempty"`
	SMSP string     `json:"smsp,omitempty"`
	// Profile names the card's profile in the OTA platform (card imports).
	Profile string `json:"profile,omitempty"`
	// ICCIDFiller: the file writes the ICCID with the trailing filler F.
	// ICCID holds the digits only.
	ICCIDFiller bool `json:"iccid_filler,omitempty"`

	KeySets []KeySet `json:"keysets,omitempty"`
	SCP81   []PSKKey `json:"scp81,omitempty"`
}

// KeySet returns the OTA key set of version kvn.
func (r *Record) KeySet(kvn int) *KeySet {
	for i := range r.KeySets {
		if r.KeySets[i].KVN == kvn {
			return &r.KeySets[i]
		}
	}
	return nil
}

// Wipe overwrites every key and code of the record.
func (r *Record) Wipe() {
	r.Ki.Wipe()
	r.OPc.Wipe()
	r.OP.Wipe()
	for i := range r.KeySets {
		r.KeySets[i].KIc.Wipe()
		r.KeySets[i].KID.Wipe()
		r.KeySets[i].KIK.Wipe()
	}
	for i := range r.SCP81 {
		r.SCP81[i].PSK.Wipe()
		r.SCP81[i].DEK.Wipe()
	}
	r.PIN1, r.PUK1, r.PIN2, r.PUK2, r.ADM1, r.ADM2 = "", "", "", "", "", ""
}

// File is a parsed perso file.
type File struct {
	Format    string     `json:"format"`
	Header    []KV       `json:"header,omitempty"`     // *HEADER DESCRIPTION lines (Customer, Quantity, Type, Profile, Batch, ...)
	InputVars []KV       `json:"input_vars,omitempty"` // var_In lines
	Variables []Variable `json:"variables"`
	Separator string     `json:"separator"` // of the data lines: "whitespace", ",", ";", "|", "tab"
	Records   []Record   `json:"-"`
	Issues    []Issue    `json:"issues"`
	// InputRows counts the order's input rows (var_In data echoed in a
	// vendor response); 0 if the file has none.
	InputRows int `json:"input_rows,omitempty"`
	// TransportKeyID is the key identifier the header names, if any.
	TransportKeyID string `json:"transport_key_id,omitempty"`
	// KeyFile: the file has a KVN column, one row per card and key set;
	// rows of the same ICCID were merged into one card.
	KeyFile bool `json:"key_file,omitempty"`
	// OPcDerived counts cards whose OPc was computed from Options.OP.
	OPcDerived int `json:"opc_derived,omitempty"`
	// Rejected counts the cards (lines, when a line could not be split) left
	// out of Records because of errors.
	Rejected  int `json:"rejected,omitempty"`
	errors    int // found, also those not listed
	warnings  int
	truncated map[string]bool // severities with more issues than are listed
	dataLines int             // card lines read, including rejected ones
	efDecoded map[string]bool
	encNames  map[string]bool // "#@ encrypted:" directive
	// PSK identity columns that were not hex and were taken as ASCII text
	asciiIdentity map[string]bool
}

// Options control parsing.
type Options struct {
	Mapping       Mapping
	TransportKeys []*TransportKey
	// LuhnWarnOnly turns an ICCID check digit mismatch into a warning (some
	// vendors print ICCIDs without the Luhn digit).
	LuhnWarnOnly bool
	// SharedIMSI allows cards with the same IMSI (multi-IMSI profiles, copies
	// of a card).
	SharedIMSI bool
	// PLMN, if set (e.g. "00101"), is the MCC+MNC every IMSI must start with.
	PLMN string
	// OP is the operator's MILENAGE OP. Files without OPc get OPc derived
	// from it and each card's Ki; files with OPc are checked against it.
	// Like the transport key, it is entered at import time and never stored.
	OP Secret
}

// Header values by normalised key (CUSTOMER, QUANTITY, TYPE, PROFILE, BATCH).
func (f *File) HeaderValue(key string) string {
	n := normName(key)
	for _, kv := range f.Header {
		if normName(kv.Key) == n {
			return kv.Value
		}
	}
	return ""
}

// Errors counts the errors found, also those not listed in Issues.
func (f *File) Errors() int { return f.errors }

// Warnings counts the warnings found, also those not listed in Issues.
func (f *File) Warnings() int { return f.warnings }

// Has reports whether a column of the file holds this kind of value.
func (f *File) Has(k Kind) bool {
	for _, v := range f.Variables {
		if v.Mapped && v.field.Kind == k {
			return true
		}
	}
	return false
}

// OK reports a file without errors.
func (f *File) OK() bool { return f.Errors() == 0 }

// Unmapped lists the variable names no alias or mapping matched.
func (f *File) Unmapped() []string {
	var out []string
	for _, v := range f.Variables {
		if !v.Mapped {
			out = append(out, v.Name)
		}
	}
	return out
}

// Wipe overwrites every key of every record.
func (f *File) Wipe() {
	for i := range f.Records {
		f.Records[i].Wipe()
	}
}

func (f *File) add(line int, sev, field, msg string) {
	n, what := &f.errors, "errors"
	if sev == SevWarning {
		n, what = &f.warnings, "warnings"
	}
	*n++
	if *n > MaxIssues {
		if !f.truncated[sev] {
			f.truncated[sev] = true
			f.Issues = append(f.Issues, Issue{Severity: SevWarning, Message: fmt.Sprintf("more than %d %s; the others are not listed", MaxIssues, what)})
		}
		return
	}
	f.Issues = append(f.Issues, Issue{Line: line, Severity: sev, Field: field, Message: msg})
}

func (f *File) errorf(line int, field, format string, a ...any) {
	f.add(line, SevError, field, fmt.Sprintf(format, a...))
}

func (f *File) warnf(line int, field, format string, a ...any) {
	f.add(line, SevWarning, field, fmt.Sprintf(format, a...))
}

// line is one input line with its 1-based number.
type line struct {
	n    int
	text string
}

var (
	reVarOut     = regexp.MustCompile(`(?i)^\s*\*?\s*var[_ ]?out\s*[:=]?\s*(.*)$`)
	reVarIn      = regexp.MustCompile(`(?i)^\s*\*?\s*var[_ ]?in\s*[:=]?\s*(.*)$`)
	reSection    = regexp.MustCompile(`(?i)^\s*\*+\s*(header|input|output)\b`)
	reStarsOnly  = regexp.MustCompile(`^\s*[*=#\-]+\s*$`)
	reHeaderLine = regexp.MustCompile(`^\s*\*?\s*([A-Za-z][A-Za-z0-9_ ./\-]{0,40}?)\s*[:=]\s*(.*?)\s*$`)
)

// Parse reads a perso file. The error is for an unreadable file (I/O, too
// large, not text, no recognisable layout); problems with the content are
// Issues in the returned File.
func Parse(r io.Reader, opts Options) (*File, error) {
	data, err := io.ReadAll(io.LimitReader(r, MaxFileSize+1))
	if err != nil {
		return nil, fmt.Errorf("read: %w", err)
	}
	if len(data) > MaxFileSize {
		return nil, fmt.Errorf("file larger than %d MiB", MaxFileSize>>20)
	}
	data = bytes.TrimPrefix(data, []byte{0xEF, 0xBB, 0xBF})
	if !utf8.Valid(data) {
		data = []byte(latin1ToUTF8(data))
	}
	if bytes.IndexByte(data, 0) >= 0 {
		return nil, errors.New("binary file (NUL bytes): not a perso output file")
	}
	var lines []line
	sc := bufio.NewScanner(bytes.NewReader(data))
	sc.Buffer(make([]byte, 0, 64<<10), MaxLineLength)
	for n := 1; sc.Scan(); n++ {
		lines = append(lines, line{n, strings.TrimRight(sc.Text(), "\r")})
	}
	if err := sc.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return nil, fmt.Errorf("a line is longer than %d KiB", MaxLineLength>>10)
		}
		return nil, err
	}
	if opts.Mapping == nil {
		opts.Mapping = Mapping{}
	}
	f := &File{efDecoded: map[string]bool{}, asciiIdentity: map[string]bool{}, encNames: map[string]bool{}, truncated: map[string]bool{}}
	dirKeyID := f.directives(lines)
	for _, l := range lines {
		if reVarOut.MatchString(l.text) {
			f.Format = FormatOUT
			break
		}
	}
	var rows []row
	if f.Format == FormatOUT {
		rows, err = f.parseOUT(lines)
	} else {
		f.Format = FormatCSV
		rows, err = f.parseCSV(data, lines)
	}
	if err != nil {
		return nil, err
	}
	f.TransportKeyID = keyIDFromHeader(f.Header)
	if dirKeyID != "" {
		f.TransportKeyID = dirKeyID
	}
	f.mapVariables(opts)
	f.buildRecords(rows, opts)
	return f, nil
}

func latin1ToUTF8(b []byte) string {
	r := make([]rune, len(b))
	for i, c := range b {
		r[i] = rune(c)
	}
	return string(r)
}

// row is one data line split into values, in variable order.
type row struct {
	n    int
	vals []string
}

// directives reads "#@ name: value" comment lines:
//
//	#@ encrypted: KIC, KID, KIK     these columns are encrypted under the transport key
//	#@ transport_key: 7             the transport key's identifier
//
// It returns the transport key id, if given.
func (f *File) directives(lines []line) string {
	id := ""
	for _, l := range lines {
		t := strings.TrimSpace(l.text)
		rest, ok := strings.CutPrefix(t, "#@")
		if !ok {
			continue
		}
		k, v, ok := strings.Cut(rest, ":")
		if !ok {
			k, v, ok = strings.Cut(rest, "=")
		}
		if !ok {
			f.warnf(l.n, "", "directive not understood (want #@ name: value)")
			continue
		}
		switch normName(k) {
		case "ENCRYPTED", "ENC":
			for _, n := range splitNames(v) {
				f.encNames[normName(n)] = true
			}
		case "TRANSPORTKEY", "TRANSPORTKEYID", "TK", "TKID":
			id = strings.TrimSpace(v)
		default:
			f.warnf(l.n, "", "unknown directive %q", strings.TrimSpace(k))
		}
	}
	return id
}

// isComment: blank, '*' and '#' lines, and "//" lines.
func isComment(s string) bool {
	t := strings.TrimSpace(s)
	return t == "" || strings.HasPrefix(t, "*") || strings.HasPrefix(t, "#") || strings.HasPrefix(t, "//")
}

// parseOUT reads the header sections, the var_Out list and the data lines.
func (f *File) parseOUT(lines []line) ([]row, error) {
	section := ""
	var inNames, outNames []string
	var inRows []row
	i := 0
	for ; i < len(lines); i++ {
		t := lines[i].text
		if m := reVarOut.FindStringSubmatch(t); m != nil {
			list := strings.TrimSpace(m[1])
			// The list may continue on the next lines (a trailing separator)
			// or start on the next line (var_Out: alone).
			for (list == "" || strings.HasSuffix(list, "/")) && i+1 < len(lines) && !isComment(lines[i+1].text) && looksLikeNameList(lines[i+1].text) {
				i++
				list += strings.TrimSpace(lines[i].text)
			}
			outNames = splitNames(list)
			i++
			break
		}
		if m := reSection.FindStringSubmatch(t); m != nil {
			section = strings.ToLower(m[1])
			continue
		}
		if reStarsOnly.MatchString(t) || strings.TrimSpace(t) == "" {
			continue
		}
		if m := reVarIn.FindStringSubmatch(t); m != nil {
			section = "input"
			rest := strings.TrimSpace(m[1])
			if hm := reHeaderLine.FindStringSubmatch(rest); hm != nil && rest != "" {
				f.InputVars = append(f.InputVars, KV{strings.TrimSpace(hm[1]), hm[2]})
			} else if rest != "" {
				// var_In: IMSI/Ser_nb — the order lists its input columns;
				// the input rows follow, and the card lines repeat them.
				inNames = splitNames(rest)
			}
			continue
		}
		if section == "input" && len(inNames) > 0 && !isComment(t) && !strings.Contains(t, ":") {
			vals := strings.Fields(t)
			if len(vals) != len(inNames) {
				f.errorf(lines[i].n, "", "input row has %d values, var_In lists %d", len(vals), len(inNames))
				continue
			}
			inRows = append(inRows, row{lines[i].n, vals})
			continue
		}
		if hm := reHeaderLine.FindStringSubmatch(t); hm != nil {
			kv := KV{strings.TrimSpace(hm[1]), hm[2]}
			if section == "input" {
				f.InputVars = append(f.InputVars, kv)
			} else {
				f.Header = append(f.Header, kv)
			}
			continue
		}
		if !isComment(t) {
			f.warnf(lines[i].n, "", "header line not understood; ignored")
		}
	}
	if len(outNames) == 0 {
		return nil, errors.New("var_Out has no variable names")
	}
	if len(inNames)+len(outNames) > MaxColumns {
		return nil, fmt.Errorf("var_In and var_Out list %d variables (limit %d)", len(inNames)+len(outNames), MaxColumns)
	}
	f.InputRows = len(inRows)
	var names []string
	var rows []row
	sep := ""
	for ; i < len(lines); i++ {
		l := lines[i]
		if isComment(l.text) {
			continue
		}
		if len(rows) >= MaxRecords {
			return nil, fmt.Errorf("more than %d cards", MaxRecords)
		}
		f.dataLines++
		if names == nil {
			// A card line holds the var_Out values, or (vendor responses that
			// echo the order) the var_In values followed by the var_Out values.
			for _, cand := range [][]string{outNames, append(append([]string{}, inNames...), outNames...)} {
				if s := detectSep(l.text, len(cand)); s != "" && (len(inNames) > 0 || len(cand) == len(outNames)) {
					names, sep = cand, s
					break
				}
			}
			if names == nil {
				f.errorf(l.n, "", "%d values, but var_Out lists %d variables", len(splitData(l.text, "whitespace")), len(outNames))
				f.Rejected++
				continue
			}
			f.Separator = sep
		}
		vals := splitData(l.text, sep)
		if len(vals) != len(names) {
			f.errorf(l.n, "", "%d values, but %d variables are listed", len(vals), len(names))
			f.Rejected++
			continue
		}
		rows = append(rows, row{l.n, vals})
	}
	if names == nil {
		names = outNames
	}
	f.Variables = make([]Variable, len(names))
	for j, n := range names {
		f.Variables[j] = Variable{Name: n}
	}
	if f.Separator == "" {
		f.Separator = "whitespace"
	}
	if len(inRows) > 0 && len(names) == len(inNames)+len(outNames) {
		f.checkEcho(inRows, rows, len(inNames))
	}
	return rows, nil
}

// checkEcho compares the order's input rows with the leading values of the
// card lines: the pairing in the order (IMSI to ICCID, say) is authoritative,
// so every input row must come back once, unchanged.
func (f *File) checkEcho(inRows, rows []row, n int) {
	want := map[string]int{}
	for _, r := range inRows {
		want[strings.Join(r.vals, " ")] = r.n
	}
	got := map[string]bool{}
	for _, r := range rows {
		k := strings.Join(r.vals[:n], " ")
		if _, ok := want[k]; !ok {
			f.errorf(r.n, "", "the input values of this card line are not an input row of the order (pairing changed?)")
			continue
		}
		if got[k] {
			f.errorf(r.n, "", "input row returned twice")
		}
		got[k] = true
	}
	for _, r := range inRows {
		if k := strings.Join(r.vals, " "); !got[k] && want[k] == r.n {
			f.errorf(r.n, "", "input row has no card line")
		}
	}
}

// looksLikeNameList: a continuation of var_Out holds names and separators
// only (no long hex or digit runs).
func looksLikeNameList(s string) bool {
	for _, tok := range splitNames(s) {
		if len(tok) > 24 || isDigits(tok) {
			return false
		}
	}
	return strings.TrimSpace(s) != ""
}

// splitNames splits a var_Out list: '/' is the usual separator; ',' ';' '|'
// and whitespace also occur.
func splitNames(s string) []string {
	var out []string
	for _, p := range strings.FieldsFunc(s, func(r rune) bool {
		return r == '/' || r == ',' || r == ';' || r == '|' || unicode.IsSpace(r)
	}) {
		if p = strings.Trim(p, `"'`); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// detectSep picks the data separator that splits a line into n values.
func detectSep(s string, n int) string {
	for _, sep := range []string{"whitespace", ";", ",", "|", "tab", "/"} {
		if len(splitData(s, sep)) == n {
			return sep
		}
	}
	return ""
}

func splitData(s, sep string) []string {
	var parts []string
	switch sep {
	case "whitespace":
		parts = strings.Fields(s)
	case "tab":
		parts = strings.Split(s, "\t")
	default:
		parts = strings.Split(s, sep)
	}
	for i := range parts {
		parts[i] = strings.Trim(strings.TrimSpace(parts[i]), `"`)
	}
	// a trailing separator ("a;b;c;") leaves an empty last value
	if sep != "whitespace" && len(parts) > 1 && parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	return parts
}

// parseCSV reads a CSV file: comment lines, then a header row, then data.
func (f *File) parseCSV(data []byte, lines []line) ([]row, error) {
	hi := -1
	for j, l := range lines {
		if !isComment(l.text) {
			hi = j
			break
		}
	}
	if hi < 0 {
		return nil, errors.New("no var_Out line and no CSV header row: not a perso output file")
	}
	head := lines[hi].text
	delim := csvDelim(head)
	var names []string
	if delim == ' ' {
		names = strings.Fields(head)
	} else {
		cr := csv.NewReader(strings.NewReader(head))
		cr.Comma, cr.LazyQuotes, cr.TrimLeadingSpace = delim, true, true
		rec, err := cr.Read()
		if err != nil {
			return nil, fmt.Errorf("CSV header: %w", err)
		}
		names = rec
	}
	known := 0
	for j := range names {
		names[j] = strings.TrimSpace(names[j])
		if fld, ok := builtin(normName(names[j])); ok && (fld.Kind == KindICCID || fld.Kind == KindIMSI) {
			known++
		}
	}
	if known == 0 {
		return nil, errors.New("no var_Out line, and the first line is not a CSV header with an ICCID or IMSI column")
	}
	if len(names) > MaxColumns {
		return nil, fmt.Errorf("%d columns (limit %d)", len(names), MaxColumns)
	}
	f.Variables = make([]Variable, len(names))
	for j, n := range names {
		f.Variables[j] = Variable{Name: n}
	}
	f.Separator = map[rune]string{',': ",", ';': ";", '\t': "tab", '|': "|", ' ': "whitespace"}[delim]
	var rows []row
	for _, l := range lines[hi+1:] {
		if isComment(l.text) {
			continue
		}
		if len(rows) >= MaxRecords {
			return nil, fmt.Errorf("more than %d cards", MaxRecords)
		}
		f.dataLines++
		var vals []string
		if delim == ' ' {
			vals = strings.Fields(l.text)
		} else {
			cr := csv.NewReader(strings.NewReader(l.text))
			cr.Comma, cr.LazyQuotes, cr.TrimLeadingSpace, cr.FieldsPerRecord = delim, true, true, -1
			rec, err := cr.Read()
			if err != nil {
				f.errorf(l.n, "", "CSV: %s", csvErr(err))
				f.Rejected++
				continue
			}
			vals = rec
		}
		for j := range vals {
			vals[j] = strings.TrimSpace(vals[j])
		}
		if len(vals) == len(names)+1 && vals[len(vals)-1] == "" {
			vals = vals[:len(names)]
		}
		if len(vals) != len(names) {
			f.errorf(l.n, "", "%d values, but the header has %d columns", len(vals), len(names))
			f.Rejected++
			continue
		}
		rows = append(rows, row{l.n, vals})
	}
	_ = data
	return rows, nil
}

// csvErr keeps the parser's reason without echoing the line.
func csvErr(err error) string {
	var pe *csv.ParseError
	if errors.As(err, &pe) {
		return pe.Err.Error()
	}
	return "unreadable line"
}

// csvDelim picks the most frequent of , ; tab | in the header row; a header
// with none of them is whitespace-separated.
func csvDelim(head string) rune {
	best, bestN := ' ', 0
	for _, d := range []rune{',', ';', '\t', '|'} {
		if n := strings.Count(head, string(d)); n > bestN {
			best, bestN = d, n
		}
	}
	return best
}

// mapVariables resolves every column, assigns transport keys and reports
// unmapped, duplicate and suspicious columns.
func (f *File) mapVariables(opts Options) {
	seen := map[string]string{}
	hinted := false
	for j := range f.Variables {
		v := &f.Variables[j]
		fld, ok := opts.Mapping.Resolve(v.Name)
		if _, enc := cutSuffixFold(strings.TrimSpace(v.Name), ":enc"); !ok && enc {
			f.errorf(0, v.Name, "only key columns can be marked :enc")
			continue
		}
		if !ok {
			f.warnf(0, v.Name, "unmapped variable: not imported (add it to a mapping file if it matters)")
			continue
		}
		if f.encNames[normName(v.Name)] {
			if !keyKinds[fld.Kind] {
				f.errorf(0, v.Name, "#@ encrypted names a column that holds no key")
			} else {
				fld.EncHint = true
			}
		}
		v.field, v.Mapped = fld, true
		v.Field = fld.String()
		if fld.EncHint {
			hinted = true
		}
		if fld.Kind == KindExtra || fld.Kind == KindIgnore {
			continue
		}
		if fld.Kind == KindKVN {
			f.KeyFile = true
		}
		if (fld.Implicit && versioned[fld.Kind]) || (fld.Kind == KindKCV && fld.Target != nil && fld.Target.Implicit && versioned[fld.Target.Kind]) {
			continue // its key version comes from the row's KVN: checked per row
		}
		if prev, dup := seen[v.Field]; dup {
			f.errorf(0, v.Name, "maps to %s, like %s", v.Field, prev)
			continue
		}
		seen[v.Field] = v.Name
	}
	if f.TransportKeyID != "" {
		for _, tk := range opts.TransportKeys {
			if tk.ID != "" && !sameKeyID(tk.ID, f.TransportKeyID) {
				f.errorf(0, "", "the file names transport key %s, the key given is id %s", f.TransportKeyID, tk.ID)
			}
		}
	}
	for j := range f.Variables {
		v := &f.Variables[j]
		if !v.Mapped {
			continue
		}
		for _, tk := range opts.TransportKeys {
			if tk.selects(v.Name, v.field, hinted) {
				if v.tk != nil {
					f.errorf(0, v.Name, "selected by two transport keys")
					continue
				}
				v.tk, v.Encrypted = tk, true
			}
		}
		if v.field.EncHint && v.tk == nil {
			f.errorf(0, v.Name, "the name marks the value as encrypted, and no transport key covers it (give one, or map the name to a plain field)")
		}
	}
	for _, tk := range opts.TransportKeys {
		used := false
		for _, v := range f.Variables {
			if v.tk == tk {
				used = true
			}
		}
		if !used {
			f.warnf(0, "", "transport key (%s) selects no column", tk.Describe())
		} else if !hinted && len(tk.Fields) == 0 && f.TransportKeyID == "" {
			// Nothing in the file says its keys are encrypted: a clear file
			// "decrypts" into valid-looking garbage unless KCVs catch it.
			f.warnf(0, "", "the file does not say its keys are encrypted (no transport key header, no :enc names); every key column was decrypted with the key given: compare the check values with the vendor's")
		}
	}
	if f.KeyFile {
		for j := range f.Variables {
			v := &f.Variables[j]
			t := v.field
			if t.Kind == KindKCV && t.Target != nil {
				t = *t.Target
			}
			if v.Mapped && t.Implicit && versioned[t.Kind] {
				v.Field = strings.SplitN(v.Field, ":"+strconv.Itoa(t.KVN), 2)[0] + " (key version from KVN)"
			}
		}
	}
	has := map[Kind]bool{}
	for _, v := range f.Variables {
		has[v.field.Kind] = true
	}
	if !has[KindICCID] {
		// Order files list the ICCID as the card serial number (var_In: IMSI/Ser_nb).
		for j := range f.Variables {
			v := &f.Variables[j]
			if isSerial(v.Name) && v.field.Kind == KindExtra {
				if _, user := opts.Mapping[normName(v.Name)]; user {
					continue
				}
				v.field, v.Field = Field{Kind: KindICCID}, "iccid"
				has[KindICCID] = true
				break
			}
		}
	}
	if !has[KindICCID] {
		f.errorf(0, "", "no ICCID column")
	}
}

func sameKeyID(a, b string) bool {
	norm := func(s string) string {
		s = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(s)), "0x")
		s = strings.TrimLeft(s, "0")
		return s
	}
	return norm(a) == norm(b)
}

// buildRecords turns rows into records, decrypting and validating. In a key
// file (a KVN column) the rows of one ICCID are merged into one card.
func (f *File) buildRecords(rows []row, opts Options) {
	type card struct {
		rec Record
		bad bool
	}
	var cards []*card
	byICCID := map[string]*card{}
	kvnCol := -1
	for j, v := range f.Variables {
		if v.Mapped && v.field.Kind == KindKVN {
			kvnCol = j
		}
	}
	for _, rw := range rows {
		rec := Record{Line: rw.n}
		kcvs := map[string][]byte{}
		bad := false
		rowKVN := 0
		if kvnCol >= 0 {
			n, err := parseKVN(rw.vals[kvnCol])
			if err != nil {
				f.errorf(rw.n, f.Variables[kvnCol].Name, "%v", err)
				bad = true
			}
			rowKVN = n
		}
		filled := map[string]string{}
		for j, raw := range rw.vals {
			vr := &f.Variables[j]
			if !vr.Mapped || vr.field.Kind == KindExtra || vr.field.Kind == KindIgnore || vr.field.Kind == KindKVN {
				continue
			}
			if raw != "" && raw != "-" {
				// Columns that differ by name can meet in one key version once the
				// row's KVN applies (KVN 2 with KIC and KIC2): never let one overwrite the other.
				eff := effectiveField(vr.field, rowKVN)
				if prev, dup := filled[eff]; dup {
					f.errorf(rw.n, vr.Name, "with this row's KVN it is %s, like %s", eff, prev)
					bad = true
					continue
				}
				filled[eff] = vr.Name
			}
			if !f.setField(&rec, vr, raw, rw.n, rowKVN, kcvs) {
				bad = true
			}
		}
		for _, target := range sortedNames(kcvs) {
			want := kcvs[target]
			key := rec.key(target)
			if len(key) == 0 {
				f.warnf(rw.n, "kcv:"+target, "check value for an empty key")
				continue
			}
			if MatchKCV(key, want) == "" {
				f.errorf(rw.n, target, "key check value does not match (wrong transport key, or a corrupt value)")
				bad = true
			}
		}
		if prev := byICCID[rec.ICCID]; kvnCol >= 0 && rec.ICCID != "" && prev != nil {
			if !f.merge(&prev.rec, &rec) {
				prev.bad = true
			}
			prev.bad = prev.bad || bad
			rec.Wipe()
			continue
		}
		c := &card{rec: rec, bad: bad}
		cards = append(cards, c)
		if rec.ICCID != "" && byICCID[rec.ICCID] == nil {
			byICCID[rec.ICCID] = c
		}
	}
	v := newValidator(f, opts)
	for _, c := range cards {
		rec := c.rec
		bad := c.bad
		if len(opts.OP) > 0 && len(rec.Ki) > 0 && !bad {
			if !f.applyOP(&rec, opts.OP) {
				bad = true
			}
		}
		if v.check(&rec) && !bad {
			f.Records = append(f.Records, rec)
		} else {
			f.Rejected++
			rec.Wipe()
		}
	}
	v.finish()
	for _, name := range sortedNames(f.efDecoded) {
		f.warnf(0, name, "values were in card file encoding (EF contents) and were decoded")
	}
	for _, name := range sortedNames(f.asciiIdentity) {
		f.warnf(0, name, "not hex: the identity is taken as the ASCII text as printed")
	}
}

// parseKVN reads a key version: decimal, or hex with 0x (or a trailing h).
// Bare hex digits (0B, 4F) are refused as ambiguous.
func parseKVN(s string) (int, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return 0, nil
	}
	var n int64
	var err error
	switch {
	case strings.HasPrefix(strings.ToLower(s), "0x"):
		n, err = strconv.ParseInt(s[2:], 16, 16)
	case strings.HasSuffix(strings.ToLower(s), "h"):
		n, err = strconv.ParseInt(s[:len(s)-1], 16, 16)
	default:
		n, err = strconv.ParseInt(s, 10, 16)
	}
	if err != nil || n < 1 || n > 127 {
		return 0, fmt.Errorf("key version %q: want 1..127 in decimal, or hex as 0x40", s)
	}
	return int(n), nil
}

// merge adds a key file row to the card of the same ICCID. Identity values
// must agree; a key set version must not come twice.
func (f *File) merge(dst, src *Record) bool {
	ok := true
	same := func(field, a, b string) string {
		if a != "" && b != "" && a != b {
			f.errorf(src.Line, field, "differs from line %d for the same ICCID", dst.Line)
			ok = false
		}
		if a == "" {
			return b
		}
		return a
	}
	dst.IMSI = same("imsi", dst.IMSI, src.IMSI)
	dst.MSISDN = same("msisdn", dst.MSISDN, src.MSISDN)
	dst.ACC = same("acc", dst.ACC, src.ACC)
	dst.SMSP = same("smsp", dst.SMSP, src.SMSP)
	dst.Profile = same("profile", dst.Profile, src.Profile)
	for _, k := range []struct {
		name     string
		dst, src *Secret
	}{{"ki", &dst.Ki, &src.Ki}, {"opc", &dst.OPc, &src.OPc}, {"op", &dst.OP, &src.OP}} {
		switch {
		case len(*k.src) == 0:
		case len(*k.dst) == 0:
			*k.dst = append(Secret(nil), *k.src...)
		case !subtleEqual(*k.dst, *k.src):
			f.errorf(src.Line, k.name, "differs from line %d for the same ICCID", dst.Line)
			ok = false
		}
	}
	if src.SQN != nil {
		if dst.SQN != nil && *dst.SQN != *src.SQN {
			f.errorf(src.Line, "sqn", "differs from line %d for the same ICCID", dst.Line)
			ok = false
		}
		dst.SQN = src.SQN
	}
	for _, c := range []struct{ d, s *SecretText }{{&dst.PIN1, &src.PIN1}, {&dst.PUK1, &src.PUK1}, {&dst.PIN2, &src.PIN2},
		{&dst.PUK2, &src.PUK2}, {&dst.ADM1, &src.ADM1}, {&dst.ADM2, &src.ADM2}} {
		*c.d = SecretText(same("code", string(*c.d), string(*c.s)))
	}
	for _, ks := range src.KeySets {
		if dst.KeySet(ks.KVN) != nil {
			f.errorf(src.Line, fmt.Sprintf("kvn %d", ks.KVN), "key set given twice for ICCID %s", dst.ICCID)
			ok = false
			continue
		}
		c := ks
		c.KIc, c.KID, c.KIK = append(Secret(nil), ks.KIc...), append(Secret(nil), ks.KID...), append(Secret(nil), ks.KIK...)
		dst.KeySets = append(dst.KeySets, c)
	}
	sort.Slice(dst.KeySets, func(i, j int) bool { return dst.KeySets[i].KVN < dst.KeySets[j].KVN })
	for _, p := range src.SCP81 {
		for _, d := range dst.SCP81 {
			if d.KVN == p.KVN {
				f.errorf(src.Line, fmt.Sprintf("kvn %d", p.KVN), "SCP81 key set given twice for ICCID %s", dst.ICCID)
				ok = false
			}
		}
		c := p
		c.PSK, c.DEK = append(Secret(nil), p.PSK...), append(Secret(nil), p.DEK...)
		dst.SCP81 = append(dst.SCP81, c)
	}
	sort.Slice(dst.SCP81, func(i, j int) bool { return dst.SCP81[i].KVN < dst.SCP81[j].KVN })
	return ok
}

// applyOP derives OPc from the operator OP, or checks the file's OPc.
func (f *File) applyOP(rec *Record, op Secret) bool {
	opc, err := DeriveOPc(rec.Ki, op)
	if err != nil {
		f.errorf(rec.Line, "opc", "cannot derive OPc: %v", err)
		return false
	}
	if len(rec.OPc) > 0 {
		ok := subtleEqual(opc, rec.OPc)
		clear(opc)
		if !ok {
			f.errorf(rec.Line, "opc", "the file's OPc does not match the OP given and the card's Ki (wrong OP, or a wrong transport key for Ki)")
		}
		return ok
	}
	rec.OPc = opc
	f.OPcDerived++
	return true
}

// setField stores one value. false: the value is unusable (reported).
func (f *File) setField(rec *Record, vr *Variable, raw string, ln, rowKVN int, kcvs map[string][]byte) bool {
	fld := vr.field
	name := vr.Name
	if raw == "" || raw == "-" {
		return true
	}
	if fld.Implicit && rowKVN > 0 {
		fld.KVN, fld.Implicit = rowKVN, false
	}
	if fld.Kind == KindKCV && fld.Target != nil && fld.Target.Implicit && rowKVN > 0 {
		t := *fld.Target
		t.KVN, t.Implicit = rowKVN, false
		fld.Target = &t
	}
	if keySetMeta[fld.Kind] {
		return f.setMeta(rec.keyset(fld.KVN), fld, name, raw, ln)
	}
	switch fld.Kind {
	case KindICCID:
		rec.ICCID = strings.TrimRight(strings.ToUpper(raw), "F")
		if !LuhnValid(rec.ICCID) {
			if d, ok := iccidFromEF(raw); ok {
				rec.ICCID = d
				f.efDecoded[name] = true
			}
		}
		rec.ICCIDFiller = strings.HasSuffix(strings.ToUpper(raw), "F") && strings.EqualFold(raw, rec.ICCID+"F")
	case KindIMSI:
		rec.IMSI = raw
		if d, ok := imsiFromEF(raw); ok {
			rec.IMSI = d
			f.efDecoded[name] = true
		}
	case KindMSISDN:
		rec.MSISDN = strings.TrimPrefix(raw, "+")
	case KindACC:
		rec.ACC = strings.ToLower(raw)
	case KindSMSP:
		rec.SMSP = raw
	case KindProfile:
		rec.Profile = raw
	case KindSQN:
		n, err := strconv.ParseUint(raw, 0, 64)
		if err != nil || n >= 1<<48 {
			f.errorf(ln, name, "SQN must be a number below 2^48")
			return false
		}
		rec.SQN = &n
	case KindPIN1, KindPUK1, KindPIN2, KindPUK2:
		code := raw
		if !isDigits(raw) || len(raw) > 8 {
			if d, ok := codeFromEF(raw); ok {
				code = d
				f.efDecoded[name] = true
			}
		}
		switch fld.Kind {
		case KindPIN1:
			rec.PIN1 = SecretText(code)
		case KindPUK1:
			rec.PUK1 = SecretText(code)
		case KindPIN2:
			rec.PIN2 = SecretText(code)
		default:
			rec.PUK2 = SecretText(code)
		}
	case KindADM1:
		rec.ADM1 = SecretText(raw)
	case KindADM2:
		rec.ADM2 = SecretText(raw)
	case KindPSKID:
		b, err := decodeHex(raw)
		if err != nil {
			// not hex: the identity as printed (ASCII)
			b = []byte(raw)
			f.asciiIdentity[name] = true
		}
		rec.scp81(fld.KVN).Identity = strings.ToLower(hexString(b))
	case KindKCV:
		b, err := decodeHex(raw)
		if err != nil || len(b) == 0 || len(b) > 16 {
			f.errorf(ln, name, "check value is not 1 to 16 bytes of hex")
			return false
		}
		kcvs[fld.Target.String()] = b
	default:
		if !keyKinds[fld.Kind] {
			return true
		}
		b, err := decodeHex(raw)
		if err != nil {
			f.errorf(ln, name, "not hex")
			return false
		}
		if vr.tk != nil {
			pt, err := vr.tk.Decrypt(b)
			clear(b)
			if err != nil {
				f.errorf(ln, name, "decrypt: %v", err)
				return false
			}
			b = pt
		}
		rec.setKey(fld, b)
	}
	return true
}

// setMeta stores a key set attribute of a key file.
func (f *File) setMeta(ks *KeySet, fld Field, name, raw string, ln int) bool {
	switch fld.Kind {
	case KindTAR:
		for _, t := range strings.FieldsFunc(raw, func(r rune) bool { return r == ' ' || r == '|' || r == '/' || r == '+' }) {
			b, err := decodeHex(t)
			if err != nil || len(b) != 3 {
				f.errorf(ln, name, "a TAR is 3 bytes (6 hex digits); several are separated by spaces or |")
				return false
			}
			ks.TARs = append(ks.TARs, hexString(b))
		}
	case KindSPI:
		b, err := decodeHex(raw)
		if err != nil || len(b) != 2 {
			f.errorf(ln, name, "SPI is 2 bytes (4 hex digits)")
			return false
		}
		ks.SPI = hexString(b)
	case KindCntr:
		n, err := strconv.ParseUint(raw, 0, 64)
		if err != nil || n >= 1<<40 {
			f.errorf(ln, name, "counter must be a number below 2^40 (5 bytes)")
			return false
		}
		ks.Counter = &n
	case KindAlg, KindKIcAlg, KindKIDAlg:
		a, ok := normAlg(raw)
		if !ok {
			f.errorf(ln, name, "algorithm must be aes, 3des or des")
			return false
		}
		if fld.Kind != KindKIDAlg {
			ks.KIcAlg = a
		}
		if fld.Kind != KindKIcAlg {
			ks.KIDAlg = a
		}
	case KindKeyLen:
		n, err := strconv.Atoi(raw)
		if err != nil || (n != 8 && n != 16 && n != 24 && n != 32) {
			f.errorf(ln, name, "key length must be 8, 16, 24 or 32 (bytes)")
			return false
		}
		ks.KeyLen = n
	}
	return true
}

// normAlg folds algorithm names: AES, AES128, AES-CBC -> aes; 3DES, TDES,
// DES3, 2DES, 3DES-CBC, DES_EDE -> 3des; DES -> des.
func normAlg(s string) (string, bool) {
	n := normName(s)
	switch {
	case strings.HasPrefix(n, "AES"):
		return "aes", true
	case strings.HasPrefix(n, "3DES"), strings.HasPrefix(n, "TDES"), strings.HasPrefix(n, "DES3"), strings.HasPrefix(n, "2DES"),
		strings.HasPrefix(n, "DESEDE"), strings.HasPrefix(n, "TRIPLEDES"):
		return "3des", true
	case n == "DES", strings.HasPrefix(n, "DESCBC"), strings.HasPrefix(n, "DESECB"):
		return "des", true
	}
	return "", false
}

func (r *Record) scp81(kvn int) *PSKKey {
	for i := range r.SCP81 {
		if r.SCP81[i].KVN == kvn {
			return &r.SCP81[i]
		}
	}
	r.SCP81 = append(r.SCP81, PSKKey{KVN: kvn})
	sort.Slice(r.SCP81, func(i, j int) bool { return r.SCP81[i].KVN < r.SCP81[j].KVN })
	return r.scp81(kvn)
}

func (r *Record) keyset(kvn int) *KeySet {
	if ks := r.KeySet(kvn); ks != nil {
		return ks
	}
	r.KeySets = append(r.KeySets, KeySet{KVN: kvn})
	sort.Slice(r.KeySets, func(i, j int) bool { return r.KeySets[i].KVN < r.KeySets[j].KVN })
	return r.KeySet(kvn)
}

func (r *Record) setKey(f Field, b []byte) {
	switch f.Kind {
	case KindKi:
		r.Ki = b
	case KindOPc:
		r.OPc = b
	case KindOP:
		r.OP = b
	case KindKIc:
		r.keyset(f.KVN).KIc = b
	case KindKID:
		r.keyset(f.KVN).KID = b
	case KindKIK:
		r.keyset(f.KVN).KIK = b
	case KindPSK:
		r.scp81(f.KVN).PSK = b
	case KindDEK:
		r.scp81(f.KVN).DEK = b
	}
}

// key returns the key named by a canonical field string ("ki", "kic:1").
func (r *Record) key(field string) Secret {
	f, err := ParseField(field)
	if err != nil {
		return nil
	}
	switch f.Kind {
	case KindKi:
		return r.Ki
	case KindOPc:
		return r.OPc
	case KindOP:
		return r.OP
	case KindKIc, KindKID, KindKIK:
		ks := r.KeySet(f.KVN)
		if ks == nil {
			return nil
		}
		return map[Kind]Secret{KindKIc: ks.KIc, KindKID: ks.KID, KindKIK: ks.KIK}[f.Kind]
	case KindPSK, KindDEK:
		for _, p := range r.SCP81 {
			if p.KVN == f.KVN {
				if f.Kind == KindPSK {
					return p.PSK
				}
				return p.DEK
			}
		}
	}
	return nil
}

// decodeHex accepts hex with optional spaces, colons and a 0x prefix.
func decodeHex(s string) ([]byte, error) {
	s = strings.TrimPrefix(strings.TrimPrefix(s, "0x"), "0X")
	s = strings.Map(func(r rune) rune {
		if r == ' ' || r == ':' {
			return -1
		}
		return r
	}, s)
	if len(s)%2 != 0 {
		return nil, errors.New("odd length")
	}
	b := make([]byte, len(s)/2)
	for i := 0; i < len(b); i++ {
		hi, ok1 := hexNibble(s[2*i])
		lo, ok2 := hexNibble(s[2*i+1])
		if !ok1 || !ok2 {
			clear(b)
			return nil, errors.New("not hex")
		}
		b[i] = hi<<4 | lo
	}
	return b, nil
}

func hexNibble(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	}
	return 0, false
}

func hexString(b []byte) string {
	const digits = "0123456789abcdef"
	out := make([]byte, 2*len(b))
	for i, c := range b {
		out[2*i], out[2*i+1] = digits[c>>4], digits[c&15]
	}
	return string(out)
}

// effectiveField is the field a column fills in a row with key version rowKVN.
func effectiveField(fld Field, rowKVN int) string {
	if fld.Implicit && rowKVN > 0 {
		fld.KVN, fld.Implicit = rowKVN, false
	}
	if fld.Kind == KindKCV && fld.Target != nil && fld.Target.Implicit && rowKVN > 0 {
		t := *fld.Target
		t.KVN, t.Implicit = rowKVN, false
		fld.Target = &t
	}
	return fld.String()
}

func sortedNames[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func subtleEqual(a, b []byte) bool { return subtle.ConstantTimeCompare(a, b) == 1 }

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
