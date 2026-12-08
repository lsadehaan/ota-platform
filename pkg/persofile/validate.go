package persofile

import (
	"crypto/sha256"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// LuhnValid reports whether the last digit of s is the Luhn check digit of
// the rest (ITU-T E.118 ICCIDs).
func LuhnValid(s string) bool {
	if len(s) < 2 || !isDigits(s) {
		return false
	}
	sum := 0
	double := false
	for i := len(s) - 1; i >= 0; i-- {
		d := int(s[i] - '0')
		if double {
			d *= 2
			if d > 9 {
				d -= 9
			}
		}
		sum += d
		double = !double
	}
	return sum%10 == 0
}

// LuhnDigit returns the check digit to append to s.
func LuhnDigit(s string) byte {
	for d := byte('0'); d <= '9'; d++ {
		if LuhnValid(s + string(d)) {
			return d
		}
	}
	return '0'
}

type validator struct {
	f      *File
	opts   Options
	iccids map[string]int
	imsis  map[string]int
	msisdn map[string]int
	kis    map[[32]byte]int
	mccs   map[string]int
}

func newValidator(f *File, opts Options) *validator {
	return &validator{f: f, opts: opts, iccids: map[string]int{}, imsis: map[string]int{}, msisdn: map[string]int{},
		kis: map[[32]byte]int{}, mccs: map[string]int{}}
}

// check validates one record. false: the record has errors and is dropped.
func (v *validator) check(r *Record) bool {
	f, ln := v.f, r.Line
	before := f.Errors()
	// ICCID
	switch {
	case r.ICCID == "":
		f.errorf(ln, "iccid", "missing")
	case !isDigits(r.ICCID):
		f.errorf(ln, "iccid", "not digits")
	case len(r.ICCID) < 18 || len(r.ICCID) > 20:
		f.errorf(ln, "iccid", "%d digits; an ICCID has 18 to 20", len(r.ICCID))
	default:
		if !LuhnValid(r.ICCID) {
			if v.opts.LuhnWarnOnly {
				f.warnf(ln, "iccid", "%s: Luhn check digit does not match", r.ICCID)
			} else {
				f.errorf(ln, "iccid", "%s: Luhn check digit does not match (expected %c for the first %d digits)",
					r.ICCID, LuhnDigit(r.ICCID[:len(r.ICCID)-1]), len(r.ICCID)-1)
			}
		}
		if !strings.HasPrefix(r.ICCID, "89") {
			f.warnf(ln, "iccid", "%s does not start with 89 (telecom)", r.ICCID)
		}
		if first, dup := v.iccids[r.ICCID]; dup {
			f.errorf(ln, "iccid", "%s also on line %d", r.ICCID, first)
		} else {
			v.iccids[r.ICCID] = ln
		}
	}
	// IMSI
	if r.IMSI != "" {
		switch {
		case !isDigits(r.IMSI):
			f.errorf(ln, "imsi", "not digits")
		case len(r.IMSI) < 6 || len(r.IMSI) > 15:
			f.errorf(ln, "imsi", "%d digits; an IMSI has 6 to 15", len(r.IMSI))
		default:
			if len(r.IMSI) < 14 {
				f.warnf(ln, "imsi", "%s has %d digits (usually 15)", r.IMSI, len(r.IMSI))
			}
			if v.opts.PLMN != "" && !strings.HasPrefix(r.IMSI, v.opts.PLMN) {
				f.errorf(ln, "imsi", "%s is not in PLMN %s", r.IMSI, v.opts.PLMN)
			}
			if r.IMSI[:3] == "000" {
				f.errorf(ln, "imsi", "%s: MCC 000 does not exist", r.IMSI)
			}
			v.mccs[r.IMSI[:3]]++
			if first, dup := v.imsis[r.IMSI]; dup {
				f.errorf(ln, "imsi", "%s also on line %d", r.IMSI, first)
			} else {
				v.imsis[r.IMSI] = ln
			}
		}
	}
	// MSISDN
	if r.MSISDN != "" {
		if !isDigits(r.MSISDN) || len(r.MSISDN) > 15 {
			f.errorf(ln, "msisdn", "must be 1 to 15 digits")
		} else if first, dup := v.msisdn[r.MSISDN]; dup {
			f.errorf(ln, "msisdn", "%s also on line %d", r.MSISDN, first)
		} else {
			v.msisdn[r.MSISDN] = ln
		}
	}
	// keys
	keyLen(f, ln, "ki", r.Ki, 16, 32)
	keyLen(f, ln, "opc", r.OPc, 16, 32)
	keyLen(f, ln, "op", r.OP, 16, 32)
	if len(r.OPc) > 0 && len(r.OP) > 0 {
		f.warnf(ln, "op", "both OP and OPc given; OPc is used")
	}
	if (len(r.OPc) > 0 || len(r.OP) > 0) && len(r.Ki) == 0 {
		f.errorf(ln, "ki", "OPc/OP without Ki")
	}
	if len(r.Ki) == 32 && len(r.OPc) == 16 {
		f.warnf(ln, "ki", "256-bit K with a 128-bit OPc: MILENAGE takes 128-bit keys, TUAK a 256-bit TOPc")
	}
	if len(r.Ki) > 0 {
		sum := sha256.Sum256(r.Ki)
		if first, dup := v.kis[sum]; dup {
			f.warnf(ln, "ki", "same Ki as line %d", first)
		} else {
			v.kis[sum] = ln
		}
	}
	for _, ks := range r.KeySets {
		p := fmt.Sprintf(":%d", ks.KVN)
		if ks.KVN < 1 || ks.KVN > 127 {
			f.errorf(ln, "kic"+p, "key version must be 1..127")
		}
		keyLen(f, ln, "kic"+p, ks.KIc, algLens(ks.KIcAlg, ks.KeyLen)...)
		keyLen(f, ln, "kid"+p, ks.KID, algLens(ks.KIDAlg, ks.KeyLen)...)
		keyLen(f, ln, "kik"+p, ks.KIK, algLens("", ks.KeyLen)...)
		if len(ks.KIc) == 0 && len(ks.KID) == 0 && len(ks.KIK) == 0 {
			f.warnf(ln, "kvn"+p, "key set attributes without keys")
		}
	}
	for _, p := range r.SCP81 {
		s := fmt.Sprintf(":%d", p.KVN)
		keyLen(f, ln, "psk"+s, p.PSK, 16, 24, 32)
		keyLen(f, ln, "dek"+s, p.DEK, 16, 24, 32)
		if len(p.Identity) > 256 {
			f.errorf(ln, "psk_id"+s, "longer than 128 bytes")
		}
	}
	// codes
	code(f, ln, "pin1", string(r.PIN1), 4, 8, true)
	code(f, ln, "pin2", string(r.PIN2), 4, 8, true)
	code(f, ln, "puk1", string(r.PUK1), 8, 8, true)
	code(f, ln, "puk2", string(r.PUK2), 8, 8, true)
	adm(f, ln, "adm1", string(r.ADM1))
	adm(f, ln, "adm2", string(r.ADM2))
	if r.ACC != "" {
		if b, err := decodeHex(r.ACC); err != nil || len(b) != 2 {
			f.errorf(ln, "acc", "must be 4 hex digits")
		}
	}
	return f.Errors() == before
}

// algLens: the key lengths an algorithm (and a declared key length) allow.
func algLens(alg string, declared int) []int {
	var lens []int
	switch alg {
	case "aes":
		lens = []int{16, 24, 32}
	case "3des":
		lens = []int{16, 24}
	case "des":
		lens = []int{8}
	default:
		lens = []int{8, 16, 24, 32}
	}
	if declared == 0 {
		return lens
	}
	for _, l := range lens {
		if l == declared {
			return []int{declared}
		}
	}
	return []int{declared} // the length check then reports the mismatch with the algorithm via the declared length
}

func keyLen(f *File, ln int, field string, k Secret, lens ...int) {
	if len(k) == 0 {
		return
	}
	for _, l := range lens {
		if len(k) == l {
			return
		}
	}
	var s []string
	for _, l := range lens {
		s = append(s, strconv.Itoa(l))
	}
	f.errorf(ln, field, "%d bytes; want %s", len(k), strings.Join(s, ", "))
}

func code(f *File, ln int, field, v string, minLen, maxLen int, digits bool) {
	if v == "" {
		return
	}
	if (digits && !isDigits(v)) || len(v) < minLen || len(v) > maxLen {
		if minLen == maxLen {
			f.errorf(ln, field, "must be %d digits", minLen)
		} else {
			f.errorf(ln, field, "must be %d to %d digits", minLen, maxLen)
		}
	}
}

// adm: 8 digits (ASCII-coded on the card) or 16 hex digits (8 bytes).
func adm(f *File, ln int, field, v string) {
	if v == "" {
		return
	}
	if isDigits(v) && len(v) >= 4 && len(v) <= 8 {
		return
	}
	if b, err := decodeHex(v); err == nil && len(b) == 8 {
		return
	}
	f.errorf(ln, field, "must be 4 to 8 digits or 16 hex digits")
}

// finish adds file-level checks: quantity, MCCs.
func (v *validator) finish() {
	f := v.f
	if q := f.HeaderValue("Quantity"); q != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(q)); err == nil && n != countLines(f) && !(f.KeyFile && n == len(v.iccids)) {
			f.warnf(0, "", "header Quantity is %d, the file has %d card lines", n, countLines(f))
		}
	}
	if len(v.mccs) > 1 {
		var m []string
		for k := range v.mccs {
			m = append(m, k)
		}
		sort.Strings(m)
		f.warnf(0, "imsi", "IMSIs from several MCCs: %s", strings.Join(m, ", "))
	}
}

// countLines counts the card lines read, including rejected ones.
func countLines(f *File) int { return f.dataLines }

// PLMNs counts IMSIs by their first five digits (MCC + two-digit MNC; the
// MNC length is not in the IMSI, so a three-digit MNC shows as its prefix).
func (f *File) PLMNs() map[string]int {
	out := map[string]int{}
	for _, r := range f.Records {
		if len(r.IMSI) >= 5 {
			out[r.IMSI[:5]]++
		}
	}
	return out
}
