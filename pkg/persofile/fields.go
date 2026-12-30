package persofile

import (
	"bufio"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
)

// Kind is what a column (an OUT file variable or a CSV header) holds.
type Kind string

const (
	KindICCID   Kind = "iccid"
	KindIMSI    Kind = "imsi"
	KindMSISDN  Kind = "msisdn"
	KindKi      Kind = "ki"  // subscriber key K / Ki
	KindOPc     Kind = "opc" // MILENAGE OPc (TUAK TOPc)
	KindOP      Kind = "op"  // MILENAGE OP (TUAK TOP)
	KindSQN     Kind = "sqn" // initial sequence number
	KindPIN1    Kind = "pin1"
	KindPUK1    Kind = "puk1"
	KindPIN2    Kind = "pin2"
	KindPUK2    Kind = "puk2"
	KindADM1    Kind = "adm1"
	KindADM2    Kind = "adm2"
	KindACC     Kind = "acc"
	KindSMSP    Kind = "smsp"
	KindProfile Kind = "profile" // the card's profile in the OTA platform, by name
	KindKIc     Kind = "kic"     // OTA ciphering key (TS 102 225), per key version
	KindKID     Kind = "kid"     // OTA signing key
	KindKIK     Kind = "kik"     // OTA key-protection key
	KindPSK     Kind = "psk"     // SCP81 TLS PSK (GP Amendment B), per key version
	KindDEK     Kind = "dek"     // SCP81 DEK
	KindPSKID   Kind = "psk_id"  // SCP81 PSK identity (hex)
	KindKCV     Kind = "kcv"     // check value of another key column
	KindKVN     Kind = "kvn"     // key version of the row's key set (key files: one row per card and key set)
	KindTAR     Kind = "tar"     // TAR(s) served by a key set (hex, several separated by space or |)
	KindSPI     Kind = "spi"     // SPI the key set is used with (2 bytes hex)
	KindCntr    Kind = "counter" // initial counter (CNTR) of the key set
	KindAlg     Kind = "alg"     // algorithm of KIc and KID (aes, 3des, des)
	KindKIcAlg  Kind = "kic_alg" // algorithm of KIc only
	KindKIDAlg  Kind = "kid_alg" // algorithm of KID only
	KindKeyLen  Kind = "keylen"  // key length in bytes of the key set
	KindExtra   Kind = "extra"   // known but not imported (serial numbers, EF contents, GP keys)
	KindIgnore  Kind = "ignore"  // mapped away by the user
)

// isSerial: a serial number column, which order files use for the ICCID.
func isSerial(name string) bool {
	switch normName(name) {
	case "SERNB", "SERIAL", "SERIALNO", "SERIALNUMBER":
		return true
	}
	return false
}

// keyKinds hold key material: hex, Secret, decryptable with a transport key.
var keyKinds = map[Kind]bool{KindKi: true, KindOPc: true, KindOP: true, KindKIc: true, KindKID: true,
	KindKIK: true, KindPSK: true, KindDEK: true}

// versioned kinds carry a key version number.
var versioned = map[Kind]bool{KindKIc: true, KindKID: true, KindKIK: true, KindPSK: true, KindDEK: true, KindPSKID: true,
	KindTAR: true, KindSPI: true, KindCntr: true, KindAlg: true, KindKIcAlg: true, KindKIDAlg: true, KindKeyLen: true}

// keySetMeta are the per key set attributes of key files.
var keySetMeta = map[Kind]bool{KindTAR: true, KindSPI: true, KindCntr: true, KindAlg: true, KindKIcAlg: true,
	KindKIDAlg: true, KindKeyLen: true}

// Field is the meaning of one column.
type Field struct {
	Kind Kind
	// KVN is the key version (key set) of KIc/KID/KIK/PSK/DEK/PSK ID. OUT
	// files number key sets KIC1, KIC2, ...; the number is taken as the KVN
	// unless a mapping file says otherwise.
	KVN int
	// Implicit: the name gives no key version (KIC, PSK, TAR). In a key
	// file with a KVN column the row's key version applies; otherwise the
	// default (1 for OTA key sets, '40' for SCP81).
	Implicit bool
	// Target is the key column a KCV column checks (Kind and KVN).
	Target *Field
	// EncHint: the name says the value is encrypted (EKI, KI_ENC, ...).
	EncHint bool
}

// String is the canonical name: "ki", "kic:1", "kcv:kic:1".
func (f Field) String() string {
	switch {
	case f.Kind == KindKCV && f.Target != nil:
		return "kcv:" + f.Target.String()
	case versioned[f.Kind]:
		return fmt.Sprintf("%s:%d", f.Kind, f.KVN)
	}
	return string(f.Kind)
}

// normName folds a variable name for matching: upper case, without spaces,
// underscores, dashes, dots and brackets. "Op_C" and "OPC" are the same.
func normName(s string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(strings.TrimSpace(s)) {
		switch r {
		case ' ', '_', '-', '.', '(', ')', '[', ']', '\t', '"', '\'':
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// Built-in aliases (normalised names). Sources: pySim's csv-format and
// card_key_provider column names, and the variable names seen in publicly
// described vendor OUT files (Ki, OPc, PIN1, PUK1, ADM1, ACC, KIC1/KID1/KIK1).
var aliases = map[string]Kind{
	"ICCID": KindICCID, "ICC": KindICCID, "ICCIDNO": KindICCID, "ICCIDNUMBER": KindICCID, "SIMICCID": KindICCID,
	"IMSI": KindIMSI, "IMSINO": KindIMSI, "IMSINUMBER": KindIMSI,
	"MSISDN": KindMSISDN, "MSISDNNO": KindMSISDN, "MSISDNNUMBER": KindMSISDN, "MDN": KindMSISDN,
	"KI": KindKi, "K": KindKi,
	"OPC": KindOPc, "TOPC": KindOPc,
	"OP": KindOP, "TOP": KindOP,
	"SQN":  KindSQN,
	"PIN1": KindPIN1, "PIN": KindPIN1, "CHV1": KindPIN1,
	"PUK1": KindPUK1, "PUK": KindPUK1, "UNBLOCKCHV1": KindPUK1, "PUKCHV1": KindPUK1,
	"PIN2": KindPIN2, "CHV2": KindPIN2,
	"PUK2": KindPUK2, "UNBLOCKCHV2": KindPUK2, "PUKCHV2": KindPUK2,
	"ADM1": KindADM1, "ADM": KindADM1, "PINADM": KindADM1, "PINADM1": KindADM1, "ADMPIN": KindADM1, "ADM1PIN": KindADM1,
	"ADM2": KindADM2, "PINADM2": KindADM2,
	"ACC":     KindACC,
	"SMSP":    KindSMSP,
	"PROFILE": KindProfile, "PROFILENAME": KindProfile,
	// Key files: key version of the row, and key set attributes.
	"KVN": KindKVN, "KEYVERSION": KindKVN, "KEYVERSIONNUMBER": KindKVN, "KEYSETVERSION": KindKVN, "KEYSET": KindKVN,
	// Serial numbers and similar: known, not imported.
	"SERNB": KindExtra, "SERIAL": KindExtra, "SERIALNO": KindExtra, "SERIALNUMBER": KindExtra, "ID": KindExtra,
	"NAME": KindExtra, "MCC": KindExtra, "MNC": KindExtra, "GRAPHREF": KindExtra,
}

var (
	// KIC1, KID02, OTA_KIC3, eKIC1, KIC1_ENC, KIC_KVN1; a bare KIC is the
	// row's key set (key files) or key set 1.
	reOTAKey = regexp.MustCompile(`^(E|ENC)?(OTA)?(KIC|KID|KIK)(KVN|KS|KEYSET)?(\d{1,3})?(ENC)?$`)
	// TAR, TAR1, SPI_KVN2, COUNTER, KIC_ALG, KEY_LENGTH
	reMeta = regexp.MustCompile(`^(TARS|TAR|SPI|COUNTERSTART|COUNTER|CNTRSTART|CNTR|ALGORITHM|ALGO|ALG|KEYALG|KICALGO|KICALG|KIDALGO|KIDALG|KEYLENGTH|KEYLEN)(KVN|KS|KEYSET)?(\d{1,3})?$`)
	// PSK, PSK1, SCP81_PSK1, TLS_PSK, ISD_TLS_PSK, DEK1, SCP81_DEK2, PSK_ID1, PSK_IDENTITY
	reSCP81 = regexp.MustCompile(`^(E|ENC)?(ISD)?(SCP81|TLS)?(PSKIDENTITY|PSKID|PSK|DEK)(KVN|KS|KEYSET)?(\d{1,3})?(ENC)?$`)
	// EKI, KI_ENC, ENC_OPC, EOPC
	reEncPlain = regexp.MustCompile(`^(E|ENC)?(KI|OPC|OP)(ENC)?$`)
	// GlobalPlatform SD keys (pySim UICC_SCP02_KIC1, SCP03_ENC_ISDR, ...): known, not imported.
	reGPKey = regexp.MustCompile(`^(UICC)?SCP0[23].*$`)
	// EF contents (EF_SPN, EFIMSI, ...): known, not imported.
	reEF = regexp.MustCompile(`^EF[A-Z0-9]+$`)
	// check values: KI_KCV, KCV_KIC1, KIC1KCV
	reKCVSuffix = regexp.MustCompile(`^(.+)KCV$`)
	reKCVPrefix = regexp.MustCompile(`^KCV(.+)$`)
)

// builtin resolves a normalised name with the built-in aliases.
func builtin(n string) (Field, bool) {
	if k, ok := aliases[n]; ok {
		return Field{Kind: k}, true
	}
	if m := reEncPlain.FindStringSubmatch(n); m != nil {
		k := map[string]Kind{"KI": KindKi, "OPC": KindOPc, "OP": KindOP}[m[2]]
		return Field{Kind: k, EncHint: m[1] != "" || m[3] != ""}, true
	}
	if m := reOTAKey.FindStringSubmatch(n); m != nil {
		return Field{Kind: Kind(strings.ToLower(m[3])), KVN: kvnOf(m[5]), Implicit: m[5] == "", EncHint: m[1] != "" || m[6] != ""}, true
	}
	if m := reMeta.FindStringSubmatch(n); m != nil {
		k := map[string]Kind{"TARS": KindTAR, "TAR": KindTAR, "SPI": KindSPI, "COUNTERSTART": KindCntr, "COUNTER": KindCntr,
			"CNTRSTART": KindCntr, "CNTR": KindCntr, "ALGORITHM": KindAlg, "ALGO": KindAlg, "ALG": KindAlg, "KEYALG": KindAlg,
			"KICALGO": KindKIcAlg, "KICALG": KindKIcAlg, "KIDALGO": KindKIDAlg, "KIDALG": KindKIDAlg,
			"KEYLENGTH": KindKeyLen, "KEYLEN": KindKeyLen}[m[1]]
		return Field{Kind: k, KVN: kvnOf(m[3]), Implicit: m[3] == ""}, true
	}
	if m := reSCP81.FindStringSubmatch(n); m != nil {
		k := map[string]Kind{"PSK": KindPSK, "DEK": KindDEK, "PSKID": KindPSKID, "PSKIDENTITY": KindPSKID}[m[4]]
		return Field{Kind: k, KVN: scp81KVN(m[6]), Implicit: m[6] == "", EncHint: m[1] != "" || m[7] != ""}, true
	}
	if reGPKey.MatchString(n) || reEF.MatchString(n) {
		return Field{Kind: KindExtra}, true
	}
	for _, re := range []*regexp.Regexp{reKCVSuffix, reKCVPrefix} {
		if m := re.FindStringSubmatch(n); m != nil {
			if t, ok := builtin(m[1]); ok && keyKinds[t.Kind] {
				t.EncHint = false
				return Field{Kind: KindKCV, Target: &t}, true
			}
		}
	}
	return Field{}, false
}

// SCP81KVN is the key version of an unnumbered SCP81 PSK/DEK column: TLS
// PSK key sets of a security domain use versions '40' to '4F' (GlobalPlatform
// Amendment B), so PSK means '40', PSKn (n = 1..16) '40'+n-1, and a number
// already in 64..79 (PSK64, PSK_79) is taken as is.
const SCP81KVN = 0x40

func scp81KVN(s string) int {
	if s == "" {
		return SCP81KVN
	}
	n, _ := strconv.Atoi(s)
	switch {
	case n >= 1 && n <= 16:
		return SCP81KVN + n - 1
	case n >= SCP81KVN && n <= SCP81KVN+15:
		return n
	}
	return n
}

func kvnOf(s string) int {
	if s == "" {
		return 1
	}
	n, _ := strconv.Atoi(s)
	return n
}

// Mapping is a user-supplied map from variable names (as in the file) to
// fields, for names the built-in aliases do not know or get wrong.
type Mapping map[string]Field

// ParseField parses a canonical field name: iccid, imsi, msisdn, ki, opc,
// op, sqn, pin1, puk1, pin2, puk2, adm1, adm2, acc, smsp, profile, kic:N, kid:N,
// kik:N, psk:N, dek:N, psk_id:N, kcv:<key field>, extra, ignore. A ":enc"
// suffix marks the value as encrypted.
func ParseField(s string) (Field, error) {
	s = strings.ToLower(strings.TrimSpace(s))
	enc := false
	if strings.HasSuffix(s, ":enc") {
		enc, s = true, strings.TrimSuffix(s, ":enc")
	}
	if rest, ok := strings.CutPrefix(s, "kcv:"); ok {
		t, err := ParseField(rest)
		if err != nil {
			return Field{}, err
		}
		if !keyKinds[t.Kind] {
			return Field{}, fmt.Errorf("kcv: %s is not a key field", rest)
		}
		return Field{Kind: KindKCV, Target: &t}, nil
	}
	name, ver, hasVer := strings.Cut(s, ":")
	k := Kind(name)
	switch k {
	case KindICCID, KindIMSI, KindMSISDN, KindKi, KindOPc, KindOP, KindSQN, KindPIN1, KindPUK1, KindPIN2, KindPUK2,
		KindADM1, KindADM2, KindACC, KindSMSP, KindProfile, KindExtra, KindIgnore, KindKVN:
		if hasVer {
			return Field{}, fmt.Errorf("%s takes no key version", name)
		}
		if enc && !keyKinds[k] {
			return Field{}, fmt.Errorf("only key fields can be encrypted, not %s", name)
		}
		return Field{Kind: k, EncHint: enc}, nil
	case KindKIc, KindKID, KindKIK, KindPSK, KindDEK, KindPSKID, KindTAR, KindSPI, KindCntr, KindAlg, KindKIcAlg,
		KindKIDAlg, KindKeyLen:
		kvn := 1
		if k == KindPSK || k == KindDEK || k == KindPSKID {
			kvn = SCP81KVN
		}
		if hasVer {
			n, err := strconv.ParseInt(ver, 0, 16)
			if err != nil || n < 1 || n > 127 {
				return Field{}, fmt.Errorf("key version %q: want 1..127", ver)
			}
			kvn = int(n)
		}
		if enc && !keyKinds[k] {
			return Field{}, fmt.Errorf("only key fields can be encrypted, not %s", name)
		}
		return Field{Kind: k, KVN: kvn, Implicit: !hasVer, EncHint: enc}, nil
	}
	return Field{}, fmt.Errorf("unknown field %q", name)
}

// ParseMapping reads a mapping file: one "NAME = field" per line (":" or ","
// work as well as "="), # comments. NAME is the variable name as in the
// file, matched case-insensitively and ignoring _ - . and spaces.
//
//	# vendor X
//	EKI        = ki:enc
//	OTA_ENC_A  = kic:1
//	OTA_MAC_A  = kid:1
//	SERIAL_NO  = ignore
func ParseMapping(r io.Reader) (Mapping, error) {
	m := Mapping{}
	sc := bufio.NewScanner(io.LimitReader(r, 1<<20))
	ln := 0
	for sc.Scan() {
		ln++
		line := strings.TrimSpace(sc.Text())
		if i := strings.Index(line, "#"); i >= 0 {
			line = strings.TrimSpace(line[:i])
		}
		if line == "" {
			continue
		}
		i := strings.IndexAny(line, "=:,")
		if i <= 0 {
			return nil, fmt.Errorf("mapping line %d: want NAME = field", ln)
		}
		name, val := normName(line[:i]), strings.TrimSpace(line[i+1:])
		if name == "" {
			return nil, fmt.Errorf("mapping line %d: empty name", ln)
		}
		f, err := ParseField(val)
		if err != nil {
			return nil, fmt.Errorf("mapping line %d: %w", ln, err)
		}
		if _, dup := m[name]; dup {
			return nil, fmt.Errorf("mapping line %d: %s mapped twice", ln, name)
		}
		m[name] = f
	}
	if err := sc.Err(); err != nil {
		return nil, fmt.Errorf("mapping: %w", err)
	}
	return m, nil
}

// Resolve gives the field of a variable name: the user mapping first, then
// the built-in aliases. ok is false for an unknown name.
//
// A name ending in ":enc" (a key file header "KIC:enc") marks the column as
// encrypted under the transport key.
func (m Mapping) Resolve(name string) (Field, bool) {
	enc := false
	if base, ok := cutSuffixFold(strings.TrimSpace(name), ":enc"); ok {
		name, enc = base, true
	}
	n := normName(name)
	f, ok := m[n]
	if !ok {
		f, ok = builtin(n)
	}
	if ok && enc {
		if !keyKinds[f.Kind] {
			return Field{}, false
		}
		f.EncHint = true
	}
	return f, ok
}

func cutSuffixFold(s, suffix string) (string, bool) {
	if len(s) >= len(suffix) && strings.EqualFold(s[len(s)-len(suffix):], suffix) {
		return s[:len(s)-len(suffix)], true
	}
	return s, false
}

// Aliases lists the built-in names per field, for documentation and the
// console's help text.
func Aliases() map[string][]string {
	out := map[string][]string{}
	for n, k := range aliases {
		out[string(k)] = append(out[string(k)], n)
	}
	out["ki"] = append(out["ki"], "EKI", "KI_ENC (encrypted)")
	out["opc"] = append(out["opc"], "EOPC", "OPC_ENC (encrypted)")
	out["kic:N"] = []string{"KIC", "KICn", "KIC_n", "OTA_KICn", "EKICn (encrypted)"}
	out["kid:N"] = []string{"KID", "KIDn", "KID_n", "OTA_KIDn", "EKIDn (encrypted)"}
	out["kik:N"] = []string{"KIK", "KIKn", "KIK_n", "OTA_KIKn", "EKIKn (encrypted)"}
	out["psk:N"] = []string{"PSK", "PSKn", "SCP81_PSKn", "TLS_PSKn", "ISD_TLS_PSK (PSK = version 40, PSKn = 40+n-1)"}
	out["dek:N"] = []string{"DEK", "DEKn", "SCP81_DEKn"}
	out["psk_id:N"] = []string{"PSK_ID", "PSK_IDn", "PSK_IDENTITY", "SCP81_PSK_IDn"}
	out["iccid"] = append(out["iccid"], "Ser_nb (when no ICCID column exists)")
	out["kcv:<key>"] = []string{"<key>_KCV", "KCV_<key>"}
	out["kic:N (also kid, kik, psk, dek, psk_id)"] = []string{"KIC_KVNn", "KIC_KSn (key file suffix form)", "<name>:enc (encrypted)"}
	out["tar:N"] = []string{"TAR", "TARS", "TARn"}
	out["spi:N"] = []string{"SPI", "SPIn"}
	out["counter:N"] = []string{"COUNTER", "CNTR", "COUNTER_START"}
	out["alg:N"] = []string{"ALG", "ALGO", "ALGORITHM", "KEY_ALG"}
	out["kic_alg:N"] = []string{"KIC_ALG"}
	out["kid_alg:N"] = []string{"KID_ALG"}
	out["keylen:N"] = []string{"KEYLEN", "KEY_LENGTH"}
	out["extra"] = append(out["extra"], "EF_* (EF contents)", "UICC_SCP02_*, SCP03_* (GlobalPlatform SD keys)")
	return out
}
