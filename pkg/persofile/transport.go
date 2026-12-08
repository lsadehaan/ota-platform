package persofile

import (
	"bufio"
	"crypto/aes"
	"crypto/cipher"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// TransportKey decrypts key values that the perso vendor encrypted under a
// transport key (also called a key-encryption key, K4 or batch key). The
// key comes from the user at import time; it is never written anywhere.
//
// It is given as one line of key=value pairs:
//
//	key=<hex> alg=aes|3des|des [mode=ecb|cbc] [iv=zero|pysim|<hex>] [pad=none|m2]
//	    [fields=ki,opc,kic,EKI,...] [kcv=<hex>] [id=<n>]
//
// preset=pysim is alg=aes mode=cbc iv=pysim: pySim's column encryption
// (contrib/csv-encrypt-columns.py, AES-CBC with an IV of 0x23 bytes).
type TransportKey struct {
	Alg  string // "aes", "3des" (two or three-key triple DES) or "des"
	Mode string // "ecb" (default) or "cbc"
	IV   []byte // CBC only; default zero
	Pad  string // "none" (default): plaintext is the whole block run; "m2": strip ISO/IEC 9797-1 method 2 padding
	// Fields selects the columns this key decrypts: canonical kinds (ki,
	// opc, kic, kic:2) or variable names as in the file (EKI, KIC1). Empty:
	// the columns whose names mark them encrypted, or, if no name does,
	// every key column.
	Fields []string
	KCV    []byte // optional check value of the transport key itself
	ID     string // optional key identifier; must match the file header's, if it names one
	key    []byte
}

// pysimIV is the fixed IV of pySim's CardKeyFieldCryptor.
var pysimIV = []byte{0x23, 0x23, 0x23, 0x23, 0x23, 0x23, 0x23, 0x23, 0x23, 0x23, 0x23, 0x23, 0x23, 0x23, 0x23, 0x23}

// ParseTransportKey parses one transport key line (see TransportKey).
func ParseTransportKey(spec string) (*TransportKey, error) {
	tk := &TransportKey{Mode: "ecb", Pad: "none"}
	var ivSpec string
	for _, tok := range strings.Fields(spec) {
		k, v, ok := strings.Cut(tok, "=")
		if !ok {
			return nil, fmt.Errorf("transport key: %q is not key=value", redactTok(tok))
		}
		switch strings.ToLower(k) {
		case "key":
			b, err := hex.DecodeString(v)
			if err != nil {
				return nil, errors.New("transport key: key is not hex")
			}
			tk.key = b
		case "alg":
			tk.Alg = strings.ToLower(v)
		case "mode":
			tk.Mode = strings.ToLower(v)
		case "iv":
			ivSpec = strings.ToLower(v)
		case "pad":
			tk.Pad = strings.ToLower(v)
		case "fields":
			for _, f := range strings.Split(v, ",") {
				if f = strings.TrimSpace(f); f != "" {
					tk.Fields = append(tk.Fields, f)
				}
			}
		case "kcv":
			b, err := hex.DecodeString(v)
			if err != nil || len(b) == 0 {
				return nil, errors.New("transport key: kcv is not hex")
			}
			tk.KCV = b
		case "id":
			tk.ID = v
		case "preset":
			if strings.ToLower(v) != "pysim" {
				return nil, fmt.Errorf("transport key: unknown preset %q", v)
			}
			tk.Alg, tk.Mode, ivSpec = "aes", "cbc", "pysim"
		default:
			return nil, fmt.Errorf("transport key: unknown parameter %q", k)
		}
	}
	if len(tk.key) == 0 {
		return nil, errors.New("transport key: key= missing")
	}
	switch tk.Alg {
	case "aes":
		if l := len(tk.key); l != 16 && l != 24 && l != 32 {
			return nil, fmt.Errorf("transport key: AES key must be 16, 24 or 32 bytes, not %d", l)
		}
	case "3des", "tdes", "des3":
		tk.Alg = "3des"
		if l := len(tk.key); l != 16 && l != 24 {
			return nil, fmt.Errorf("transport key: triple DES key must be 16 or 24 bytes, not %d", l)
		}
	case "des":
		if len(tk.key) != 8 {
			return nil, fmt.Errorf("transport key: DES key must be 8 bytes, not %d", len(tk.key))
		}
	case "":
		return nil, errors.New("transport key: alg= missing (aes, 3des or des; a 16-byte key can be either)")
	default:
		return nil, fmt.Errorf("transport key: unknown alg %q", tk.Alg)
	}
	switch tk.Mode {
	case "ecb", "cbc":
	default:
		return nil, fmt.Errorf("transport key: mode must be ecb or cbc, not %q", tk.Mode)
	}
	switch tk.Pad {
	case "none", "m2":
	default:
		return nil, fmt.Errorf("transport key: pad must be none or m2, not %q", tk.Pad)
	}
	bs := tk.blockSize()
	switch ivSpec {
	case "", "zero":
		tk.IV = make([]byte, bs)
	case "pysim":
		if bs != 16 {
			return nil, errors.New("transport key: iv=pysim needs alg=aes")
		}
		tk.IV = append([]byte(nil), pysimIV...)
	default:
		b, err := hex.DecodeString(ivSpec)
		if err != nil || len(b) != bs {
			return nil, fmt.Errorf("transport key: iv must be zero, pysim or %d bytes of hex", bs)
		}
		tk.IV = b
	}
	if tk.Mode == "ecb" && ivSpec != "" && ivSpec != "zero" {
		return nil, errors.New("transport key: iv is for mode=cbc")
	}
	if tk.KCV != nil && MatchKCV(tk.key, tk.KCV) == "" {
		tk.Wipe()
		return nil, errors.New("transport key: the check value does not match the key (wrong key?)")
	}
	return tk, nil
}

// ParseTransportKeys reads one transport key per line (# comments). Several
// keys must select different columns with fields=.
func ParseTransportKeys(r io.Reader) ([]*TransportKey, error) {
	var out []*TransportKey
	sc := bufio.NewScanner(io.LimitReader(r, 64<<10))
	ln := 0
	for sc.Scan() {
		ln++
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		tk, err := ParseTransportKey(line)
		if err != nil {
			for _, k := range out {
				k.Wipe()
			}
			return nil, fmt.Errorf("line %d: %w", ln, err)
		}
		out = append(out, tk)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(out) > 1 {
		for _, k := range out {
			if len(k.Fields) == 0 {
				for _, k := range out {
					k.Wipe()
				}
				return nil, errors.New("several transport keys: each needs fields=")
			}
		}
	}
	return out, nil
}

// redactTok hides anything after "key=" in an error message.
func redactTok(tok string) string {
	if strings.HasPrefix(strings.ToLower(tok), "key") {
		return "key…"
	}
	if len(tok) > 16 {
		return tok[:16] + "…"
	}
	return tok
}

// Describe is safe to show: algorithm, mode, IV choice, key check value.
func (tk *TransportKey) Describe() string {
	iv := ""
	if tk.Mode == "cbc" {
		switch {
		case subtle.ConstantTimeCompare(tk.IV, pysimIV) == 1:
			iv = " iv=pysim"
		case isZero(tk.IV):
			iv = " iv=zero"
		default:
			iv = " iv=custom"
		}
	}
	s := fmt.Sprintf("%s-%s%s, KCV %s", strings.ToUpper(tk.Alg), strings.ToUpper(tk.Mode), iv, hex.EncodeToString(tk.checkValue()))
	if tk.ID != "" {
		s += ", id " + tk.ID
	}
	if len(tk.Fields) > 0 {
		s += ", fields " + strings.Join(tk.Fields, ",")
	}
	return s
}

func (tk *TransportKey) checkValue() []byte {
	if tk.Alg == "aes" {
		return kcvAES(tk.key, 0)
	}
	return kcvDES(tk.key)
}

// Wipe overwrites the key.
func (tk *TransportKey) Wipe() { clear(tk.key) }

func (tk *TransportKey) blockSize() int {
	if tk.Alg == "aes" {
		return aes.BlockSize
	}
	return 8
}

func (tk *TransportKey) block() (cipher.Block, error) {
	if tk.Alg == "aes" {
		return aes.NewCipher(tk.key)
	}
	return desCipher(tk.key)
}

// Decrypt decrypts one encrypted value.
func (tk *TransportKey) Decrypt(ct []byte) ([]byte, error) {
	bs := tk.blockSize()
	if len(ct) == 0 || len(ct)%bs != 0 {
		return nil, fmt.Errorf("encrypted value is %d bytes, not a multiple of the %d-byte block", len(ct), bs)
	}
	b, err := tk.block()
	if err != nil {
		return nil, err
	}
	pt := make([]byte, len(ct))
	if tk.Mode == "cbc" {
		cipher.NewCBCDecrypter(b, tk.IV).CryptBlocks(pt, ct)
	} else {
		for i := 0; i < len(ct); i += bs {
			b.Decrypt(pt[i:i+bs], ct[i:i+bs])
		}
	}
	if tk.Pad == "m2" {
		i := len(pt) - 1
		for i >= 0 && pt[i] == 0 {
			i--
		}
		if i < 0 || pt[i] != 0x80 {
			clear(pt)
			return nil, errors.New("no ISO 9797-1 method 2 padding after decryption (wrong key or pad=)")
		}
		clear(pt[i:])
		pt = pt[:i]
	}
	return pt, nil
}

// Encrypt is the inverse of Decrypt, for tests and for generating synthetic
// files.
func (tk *TransportKey) Encrypt(pt []byte) ([]byte, error) {
	bs := tk.blockSize()
	in := append([]byte(nil), pt...)
	if tk.Pad == "m2" {
		in = append(in, 0x80)
		for len(in)%bs != 0 {
			in = append(in, 0)
		}
	}
	if len(in)%bs != 0 {
		return nil, fmt.Errorf("value is %d bytes, not a multiple of the %d-byte block", len(in), bs)
	}
	b, err := tk.block()
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(in))
	if tk.Mode == "cbc" {
		cipher.NewCBCEncrypter(b, tk.IV).CryptBlocks(out, in)
	} else {
		for i := 0; i < len(in); i += bs {
			b.Encrypt(out[i:i+bs], in[i:i+bs])
		}
	}
	clear(in)
	return out, nil
}

// selects reports whether the key decrypts the column with this name and
// field. hinted: some column of the file is marked encrypted by name.
func (tk *TransportKey) selects(name string, f Field, hinted bool) bool {
	if !keyKinds[f.Kind] {
		return false
	}
	if len(tk.Fields) == 0 {
		if hinted {
			return f.EncHint
		}
		return true
	}
	n := normName(name)
	for _, sel := range tk.Fields {
		if normName(sel) == n {
			return true
		}
		if pf, err := ParseField(sel); err == nil {
			if pf.Kind == f.Kind && (!versioned[f.Kind] || !strings.Contains(sel, ":") || pf.KVN == f.KVN) {
				return true
			}
		}
	}
	return false
}

func isZero(b []byte) bool {
	for _, x := range b {
		if x != 0 {
			return false
		}
	}
	return true
}

// keyIDFromHeader finds a transport key identifier in the header lines:
// "Transport_key: 3", "TK index : 2", "K4: 1", "Key_ID: 7".
func keyIDFromHeader(h []KV) string {
	for _, kv := range h {
		switch normName(kv.Key) {
		case "TRANSPORTKEY", "TRANSPORTKEYID", "TRANSPORTKEYINDEX", "TK", "TKID", "TKINDEX", "K4", "K4ID",
			"KEYID", "KEYINDEX", "BATCHKEY", "BATCHKEYID":
			v := strings.TrimSpace(kv.Value)
			if _, err := strconv.ParseUint(strings.TrimPrefix(strings.ToLower(v), "0x"), 16, 32); err == nil {
				return v
			}
		}
	}
	return ""
}
