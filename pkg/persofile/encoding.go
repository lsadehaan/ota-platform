package persofile

import (
	"crypto/aes"
	"encoding/hex"
	"errors"
	"strings"
)

// Perso machine files carry identities as card file contents rather than as
// numbers. These turn them back into numbers; each is applied only when the
// plain reading is invalid and the decoded one is valid.

// iccidFromEF decodes EF.ICCID content: 10 bytes, nibble-swapped BCD, F
// filler (TS 102 221 13.2). ok only for a valid ICCID (89..., Luhn).
func iccidFromEF(s string) (string, bool) {
	if len(s) != 20 {
		return "", false
	}
	d := swapNibbles(s)
	d = strings.TrimRight(strings.ToUpper(d), "F")
	if !isDigits(d) || !strings.HasPrefix(d, "89") || !LuhnValid(d) {
		return "", false
	}
	return d, true
}

// imsiFromEF decodes EF.IMSI content (TS 31.102 4.2.2): length byte, then
// the parity nibble and the digits, nibble-swapped, F filler.
func imsiFromEF(s string) (string, bool) {
	if len(s) != 18 || !strings.HasPrefix(s, "08") {
		return "", false
	}
	d := swapNibbles(s[2:])
	if d == "" {
		return "", false
	}
	d = strings.TrimRight(strings.ToUpper(d[1:]), "F")
	if !isDigits(d) || len(d) < 6 {
		return "", false
	}
	return d, true
}

func swapNibbles(s string) string {
	if len(s)%2 != 0 {
		return ""
	}
	b := []byte(s)
	for i := 0; i+1 < len(b); i += 2 {
		b[i], b[i+1] = b[i+1], b[i]
	}
	return string(b)
}

// codeFromEF decodes a PIN/PUK/ADM code stored as ASCII digits in hex, FF
// padded to 8 bytes ("31303130FFFFFFFF" is "1010").
func codeFromEF(s string) (string, bool) {
	if len(s) != 16 {
		return "", false
	}
	b, err := decodeHex(s)
	if err != nil {
		return "", false
	}
	var out []byte
	for i, c := range b {
		if c == 0xFF {
			for _, rest := range b[i:] {
				if rest != 0xFF {
					return "", false
				}
			}
			break
		}
		if c < '0' || c > '9' {
			return "", false
		}
		out = append(out, c)
	}
	if len(out) < 4 {
		return "", false
	}
	return string(out), true
}

// DeriveOPc computes the MILENAGE OPc from the operator's OP and the card's
// K: OPc = AES-128_K(OP) XOR OP (TS 35.206 4.1).
func DeriveOPc(k, op []byte) ([]byte, error) {
	if len(k) != 16 || len(op) != 16 {
		return nil, errors.New("OPc: K and OP must be 16 bytes")
	}
	b, err := aes.NewCipher(k)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 16)
	b.Encrypt(out, op)
	for i := range out {
		out[i] ^= op[i]
	}
	return out, nil
}

// ParseOP reads "<hex> [kcv=<hex>]": a 16-byte OP, checked against its KCV
// (AES, block of zeros) when one is given.
func ParseOP(s string) (Secret, error) {
	fields := strings.Fields(s)
	if len(fields) == 0 {
		return nil, errors.New("OP: empty")
	}
	op, err := hex.DecodeString(strings.TrimPrefix(fields[0], "op="))
	if err != nil || len(op) != 16 {
		return nil, errors.New("OP: want 16 bytes of hex")
	}
	for _, f := range fields[1:] {
		v, ok := strings.CutPrefix(f, "kcv=")
		if !ok {
			return nil, errors.New("OP: only kcv=<hex> may follow the value")
		}
		want, err := hex.DecodeString(v)
		if err != nil || MatchKCV(op, want) == "" {
			clear(op)
			return nil, errors.New("OP: the check value does not match (typing error?)")
		}
	}
	return op, nil
}
