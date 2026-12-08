package persofile

import (
	"encoding/json"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
)

// Report is the dry-run summary of a parsed file. It holds no key values:
// keys appear as their length and check value.
type Report struct {
	Format         string         `json:"format"`
	Separator      string         `json:"separator"`
	Header         []KV           `json:"header,omitempty"`
	InputVars      []KV           `json:"input_vars,omitempty"`
	Variables      []Variable     `json:"variables"`
	Unmapped       []string       `json:"unmapped"`
	TransportKeyID string         `json:"transport_key_id,omitempty"`
	KeyFile        bool           `json:"key_file,omitempty"`
	InputRows      int            `json:"input_rows,omitempty"`
	OPcDerived     int            `json:"opc_derived,omitempty"`
	Cards          int            `json:"cards"`      // records without errors
	CardLines      int            `json:"card_lines"` // data lines read
	Errors         int            `json:"errors"`
	Warnings       int            `json:"warnings"`
	Issues         []Issue        `json:"issues"`
	PLMNs          map[string]int `json:"plmns,omitempty"`
	Contents       Contents       `json:"contents"`
	Sample         []CardSummary  `json:"sample,omitempty"` // the first cards, masked
}

// Contents counts what the cards carry.
type Contents struct {
	IMSI    int   `json:"imsi"`
	MSISDN  int   `json:"msisdn"`
	Ki      int   `json:"ki"`
	OPc     int   `json:"opc"`
	OP      int   `json:"op"`
	SQN     int   `json:"sqn"`
	PINs    int   `json:"pins"`
	ADM     int   `json:"adm"`
	OTAKVNs []int `json:"ota_kvns,omitempty"`   // key versions with KIc/KID/KIK
	SCP81   []int `json:"scp81_kvns,omitempty"` // key versions with a PSK
}

// CardSummary is one card with masked keys.
type CardSummary struct {
	Line   int               `json:"line"`
	ICCID  string            `json:"iccid"`
	IMSI   string            `json:"imsi,omitempty"`
	MSISDN string            `json:"msisdn,omitempty"`
	Keys   map[string]string `json:"keys,omitempty"` // field -> "16 bytes, KCV 1a2b3c"
	// Key set attributes from a key file: "kvn 1" -> "aes/aes, TAR b00011, SPI 1621, counter 0".
	KeySets map[string]string `json:"keysets,omitempty"`
}

// Summary masks a record.
func (r *Record) Summary() CardSummary {
	c := CardSummary{Line: r.Line, ICCID: r.ICCID, IMSI: r.IMSI, MSISDN: r.MSISDN, Keys: map[string]string{}}
	put := func(k string, s Secret) {
		if len(s) > 0 {
			c.Keys[k] = s.Masked()
		}
	}
	put("ki", r.Ki)
	put("opc", r.OPc)
	put("op", r.OP)
	for _, ks := range r.KeySets {
		put(fmt.Sprintf("kic:%d", ks.KVN), ks.KIc)
		put(fmt.Sprintf("kid:%d", ks.KVN), ks.KID)
		put(fmt.Sprintf("kik:%d", ks.KVN), ks.KIK)
		var a []string
		if ks.KIcAlg != "" || ks.KIDAlg != "" {
			a = append(a, ks.KIcAlg+"/"+ks.KIDAlg)
		}
		if ks.KeyLen > 0 {
			a = append(a, fmt.Sprintf("%d-byte keys", ks.KeyLen))
		}
		if len(ks.TARs) > 0 {
			a = append(a, "TAR "+strings.Join(ks.TARs, " "))
		}
		if ks.SPI != "" {
			a = append(a, "SPI "+ks.SPI)
		}
		if ks.Counter != nil {
			a = append(a, fmt.Sprintf("counter %d", *ks.Counter))
		}
		if len(a) > 0 {
			if c.KeySets == nil {
				c.KeySets = map[string]string{}
			}
			c.KeySets[fmt.Sprintf("kvn %d", ks.KVN)] = strings.Join(a, ", ")
		}
	}
	for _, p := range r.SCP81 {
		put(fmt.Sprintf("psk:%d", p.KVN), p.PSK)
		put(fmt.Sprintf("dek:%d", p.KVN), p.DEK)
	}
	return c
}

// Report builds the dry-run report; sample is how many masked cards to list.
func (f *File) Report(sample int) Report {
	rep := Report{Format: f.Format, Separator: f.Separator, Header: safeKVs(f.Header), InputVars: safeKVs(f.InputVars),
		Variables: f.Variables, Unmapped: f.Unmapped(), TransportKeyID: f.TransportKeyID,
		KeyFile: f.KeyFile, InputRows: f.InputRows, OPcDerived: f.OPcDerived,
		Cards: len(f.Records), CardLines: countLines(f), Errors: f.Errors(), Warnings: f.Warnings(),
		Issues: f.Issues, PLMNs: f.PLMNs()}
	if rep.Unmapped == nil {
		rep.Unmapped = []string{}
	}
	if rep.Issues == nil {
		rep.Issues = []Issue{}
	}
	ota, scp := map[int]bool{}, map[int]bool{}
	for i := range f.Records {
		r := &f.Records[i]
		c := &rep.Contents
		inc := func(n *int, ok bool) {
			if ok {
				*n++
			}
		}
		inc(&c.IMSI, r.IMSI != "")
		inc(&c.MSISDN, r.MSISDN != "")
		inc(&c.Ki, len(r.Ki) > 0)
		inc(&c.OPc, len(r.OPc) > 0)
		inc(&c.OP, len(r.OP) > 0)
		inc(&c.SQN, r.SQN != nil)
		inc(&c.PINs, r.PIN1 != "" || r.PUK1 != "")
		inc(&c.ADM, r.ADM1 != "")
		for _, ks := range r.KeySets {
			ota[ks.KVN] = true
		}
		for _, p := range r.SCP81 {
			if len(p.PSK) > 0 {
				scp[p.KVN] = true
			}
		}
		if i < sample {
			rep.Sample = append(rep.Sample, r.Summary())
		}
	}
	rep.Contents.OTAKVNs = sortedKeys(ota)
	rep.Contents.SCP81 = sortedKeys(scp)
	return rep
}

func sortedKeys(m map[int]bool) []int {
	var out []int
	for k := range m {
		out = append(out, k)
	}
	sort.Ints(out)
	return out
}

// WriteText prints the report for a terminal.
func (rep Report) WriteText(w io.Writer) {
	p := func(format string, a ...any) { _, _ = fmt.Fprintf(w, format, a...) }
	p("format: %s (separator %s)\n", rep.Format, rep.Separator)
	for _, kv := range rep.Header {
		p("  %s: %s\n", kv.Key, kv.Value)
	}
	if rep.TransportKeyID != "" {
		p("  transport key named by the file: %s\n", rep.TransportKeyID)
	}
	p("variables:\n")
	for _, v := range rep.Variables {
		switch {
		case !v.Mapped:
			p("  %-14s  UNMAPPED (not imported)\n", v.Name)
		case v.Encrypted:
			p("  %-14s  %s (decrypted with the transport key)\n", v.Name, v.Field)
		default:
			p("  %-14s  %s\n", v.Name, v.Field)
		}
	}
	c := rep.Contents
	if rep.KeyFile {
		p("key file: one row per card and key set (KVN column); rows of one ICCID merged\n")
	}
	if rep.OPcDerived > 0 {
		p("OPc derived from the OP given: %d cards\n", rep.OPcDerived)
	}
	p("cards: %d accepted of %d lines; %d errors, %d warnings\n", rep.Cards, rep.CardLines, rep.Errors, rep.Warnings)
	p("contents: IMSI %d, MSISDN %d, Ki %d, OPc %d, OP %d, SQN %d, PIN/PUK %d, ADM %d", c.IMSI, c.MSISDN, c.Ki, c.OPc, c.OP, c.SQN, c.PINs, c.ADM)
	if len(c.OTAKVNs) > 0 {
		p(", OTA key sets %v", c.OTAKVNs)
	}
	if len(c.SCP81) > 0 {
		p(", SCP81 PSK key sets %v", c.SCP81)
	}
	p("\n")
	if len(rep.PLMNs) > 0 {
		var ks []string
		for k, n := range rep.PLMNs {
			ks = append(ks, fmt.Sprintf("%s…: %d", k, n))
		}
		sort.Strings(ks)
		p("IMSI prefixes: %s\n", strings.Join(ks, ", "))
	}
	for _, s := range rep.Sample {
		p("  line %d: ICCID %s IMSI %s", s.Line, s.ICCID, s.IMSI)
		if s.MSISDN != "" {
			p(" MSISDN %s", s.MSISDN)
		}
		var ks []string
		for _, k := range sortedNames(s.KeySets) {
			p("; %s: %s", k, s.KeySets[k])
		}
		for k := range s.Keys {
			ks = append(ks, k)
		}
		sort.Strings(ks)
		for _, k := range ks {
			p("; %s %s", k, s.Keys[k])
		}
		p("\n")
	}
	for _, i := range rep.Issues {
		p("%s\n", i)
	}
}

// ExportRecord is a record with its keys in clear hex, for handing to a
// provisioning tool over a pipe. Never log or store it.
type ExportRecord struct {
	Line   int     `json:"line"`
	ICCID  string  `json:"iccid"`
	IMSI   string  `json:"imsi,omitempty"`
	MSISDN string  `json:"msisdn,omitempty"`
	Ki     string  `json:"ki,omitempty"`
	OPc    string  `json:"opc,omitempty"`
	OP     string  `json:"op,omitempty"`
	SQN    *uint64 `json:"sqn,omitempty"`
	ACC    string  `json:"acc,omitempty"`
	SMSP   string  `json:"smsp,omitempty"`
	// KCVs of Ki/OPc for display and for the batch record.
	KiKCV   string         `json:"ki_kcv,omitempty"`
	OPcKCV  string         `json:"opc_kcv,omitempty"`
	KeySets []ExportKeySet `json:"keysets,omitempty"`
	SCP81   []struct {
		KVN      int    `json:"kvn"`
		PSK      string `json:"psk,omitempty"`
		DEK      string `json:"dek,omitempty"`
		Identity string `json:"identity,omitempty"`
	} `json:"scp81,omitempty"`
}

// ExportKeySet is a key set with clear keys.
type ExportKeySet struct {
	KVN     int      `json:"kvn"`
	KIc     string   `json:"kic,omitempty"`
	KID     string   `json:"kid,omitempty"`
	KIK     string   `json:"kik,omitempty"`
	KIcAlg  string   `json:"kic_alg,omitempty"`
	KIDAlg  string   `json:"kid_alg,omitempty"`
	KeyLen  int      `json:"key_len,omitempty"`
	TARs    []string `json:"tars,omitempty"`
	SPI     string   `json:"spi,omitempty"`
	Counter *uint64  `json:"counter,omitempty"`
}

// Export returns the records with keys in clear. PINs, PUKs and ADM codes
// are not exported: nothing downstream needs them.
func (f *File) Export() []ExportRecord {
	out := make([]ExportRecord, 0, len(f.Records))
	for _, r := range f.Records {
		e := ExportRecord{Line: r.Line, ICCID: r.ICCID, IMSI: r.IMSI, MSISDN: r.MSISDN, Ki: r.Ki.Hex(),
			OPc: r.OPc.Hex(), OP: r.OP.Hex(), SQN: r.SQN, ACC: r.ACC, SMSP: r.SMSP}
		if k := KCV(r.Ki); k != nil {
			e.KiKCV = hexString(k)
		}
		if k := KCV(r.OPc); k != nil {
			e.OPcKCV = hexString(k)
		}
		for _, ks := range r.KeySets {
			e.KeySets = append(e.KeySets, ExportKeySet{KVN: ks.KVN, KIc: ks.KIc.Hex(), KID: ks.KID.Hex(), KIK: ks.KIK.Hex(),
				KIcAlg: ks.KIcAlg, KIDAlg: ks.KIDAlg, KeyLen: ks.KeyLen, TARs: ks.TARs, SPI: ks.SPI, Counter: ks.Counter})
		}
		for _, p := range r.SCP81 {
			e.SCP81 = append(e.SCP81, struct {
				KVN      int    `json:"kvn"`
				PSK      string `json:"psk,omitempty"`
				DEK      string `json:"dek,omitempty"`
				Identity string `json:"identity,omitempty"`
			}{p.KVN, p.PSK.Hex(), p.DEK.Hex(), p.Identity})
		}
		out = append(out, e)
	}
	return out
}

// WriteExport writes {"report": ..., "records": [...]} with keys in clear.
func (f *File) WriteExport(w io.Writer) error {
	enc := json.NewEncoder(w)
	return enc.Encode(struct {
		Report  Report         `json:"report"`
		Records []ExportRecord `json:"records"`
	}{f.Report(0), f.Export()})
}

// Header and input values are shown only for names known to carry plain
// batch metadata (reSafeName), key indexes as short numbers (reIndexName),
// and decimal identities (ICCID/IMSI start values). Everything else, and
// anything holding a long hex string, is masked: vendors put PINs, OPs and
// key material into headers too.
var (
	reSafeName  = regexp.MustCompile(`^(CUSTOMER|OPERATOR|QUANTITY|QTY|(SIM )?TYPE|CARD TYPE|PROFILE|ELECTRICAL PROFILE|GRAPHICAL PROFILE|BATCH|BATCH (NO|NUMBER|ID)|ARTWORK|GRAPH (PROFILE|REF)|DATE|VENDOR|SUPPLIER|ORDER|ORDER (NO|NUMBER|ID)|PO|REFERENCE|REF|PRINT REF|SMSC|SMSC ADDRESS|VERSION|FORMAT|DESCRIPTION|COMMENT|LABEL|NETWORK|MCC|MNC|SPN|HLR)$`)
	reIndexName = regexp.MustCompile(`^(TRANSPORT KEY|TRANSPORT KEY (ID|INDEX|NO)|TK|TK (ID|INDEX)|K4|K4 (ID|INDEX)|KEY (ID|INDEX)|KEYSET)$`)
	reIdentName = regexp.MustCompile(`^(ICCID|IMSI|SER NB|SERIAL|SERIAL NUMBER|MSISDN)$`)
	reLongHex   = regexp.MustCompile(`(?i)[0-9a-f]{16,}`)
)

func safeKVs(in []KV) []KV {
	out := make([]KV, len(in))
	for i, kv := range in {
		out[i] = kv
		v := strings.TrimSpace(kv.Value)
		n := normSecretName(kv.Key)
		show := v == "" ||
			(reSafeName.MatchString(n) && !reLongHex.MatchString(v)) ||
			(reIndexName.MatchString(n) && len(v) <= 4 && isDigits(v)) ||
			(reIdentName.MatchString(n) && isDigits(v) && len(v) >= 6 && len(v) <= 20)
		if !show {
			out[i].Value = fmt.Sprintf("(hidden, %d characters)", len(v))
		}
	}
	return out
}

func normSecretName(k string) string {
	k = strings.NewReplacer("_", " ", "-", " ", ".", " ", ":", " ").Replace(strings.ToUpper(k))
	return strings.Join(strings.Fields(k), " ")
}
