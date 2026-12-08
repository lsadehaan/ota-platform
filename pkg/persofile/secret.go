package persofile

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/des"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
)

// Secret is key material read from a perso file (Ki, OPc, KIc, PSK, ...).
// Every way of printing it (String, %v, %x, %s, JSON) shows the masked form:
// the length and a key check value, never the key. Hex is the one call that
// returns the value, for code that hands the key on.
type Secret []byte

// Hex returns the key in hex. Callers must not log it.
func (s Secret) Hex() string { return hex.EncodeToString(s) }

// Masked describes the key without revealing it, e.g. "16 bytes, KCV 1a2b3c".
func (s Secret) Masked() string {
	if len(s) == 0 {
		return ""
	}
	if kcv := KCV(s); kcv != nil {
		return fmt.Sprintf("%d bytes, KCV %s", len(s), hex.EncodeToString(kcv))
	}
	return fmt.Sprintf("%d bytes", len(s))
}

func (s Secret) String() string   { return s.Masked() }
func (s Secret) GoString() string { return s.Masked() }

// Format prints the masked form for every verb, %x included.
func (s Secret) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, s.Masked()) }

// MarshalJSON writes the masked form.
func (s Secret) MarshalJSON() ([]byte, error) { return json.Marshal(s.Masked()) }

// Wipe overwrites the key.
func (s Secret) Wipe() { clear(s) }

// SecretText is a PIN, PUK or ADM code. Printing shows only its length.
type SecretText string

// Value returns the code. Callers must not log it.
func (s SecretText) Value() string { return string(s) }

func (s SecretText) String() string {
	if s == "" {
		return ""
	}
	return fmt.Sprintf("%d characters", len(s))
}
func (s SecretText) GoString() string                      { return s.String() }
func (s SecretText) Format(f fmt.State, _ rune)            { _, _ = io.WriteString(f, s.String()) }
func (s SecretText) MarshalJSON() ([]byte, error)          { return json.Marshal(s.String()) }
func (s SecretText) MarshalText() (text []byte, err error) { return []byte(s.String()), nil }

// KCV returns the 3-byte key check value most key forms and vendor files
// print: the key encrypts a block of zeros, with AES for 16, 24 and 32-byte
// keys and DES / triple DES for 8-byte keys. A 16-byte key is ambiguous (AES-128
// or two-key triple DES); KCV uses AES, KCVs lists both. nil for other lengths.
func KCV(key []byte) []byte {
	switch len(key) {
	case 16, 24, 32:
		return kcvAES(key, 0x00)
	case 8:
		return kcvDES(key)
	}
	return nil
}

// KCVMethod names a way of computing a check value.
type KCVMethod string

const (
	KCVAESZero KCVMethod = "aes-zero" // AES, block of 00 (common)
	KCVAESOnes KCVMethod = "aes-01"   // AES, block of 01 (GlobalPlatform AES keys)
	KCVDESZero KCVMethod = "des-zero" // DES / triple DES, block of 00
)

// KCVs returns the check values of key under every method that applies to
// its length.
func KCVs(key []byte) map[KCVMethod][]byte {
	out := map[KCVMethod][]byte{}
	switch len(key) {
	case 16, 24, 32:
		out[KCVAESZero] = kcvAES(key, 0x00)
		out[KCVAESOnes] = kcvAES(key, 0x01)
	}
	switch len(key) {
	case 8, 16, 24:
		out[KCVDESZero] = kcvDES(key)
	}
	return out
}

// MatchKCV reports which method gives want (a 1 to 16-byte prefix of the
// encrypted block), or "" if none.
func MatchKCV(key, want []byte) KCVMethod {
	if len(want) == 0 {
		return ""
	}
	type try struct {
		m    KCVMethod
		full []byte
	}
	var tries []try
	switch len(key) {
	case 16, 24, 32:
		tries = append(tries, try{KCVAESZero, kcvAESFull(key, 0x00)}, try{KCVAESOnes, kcvAESFull(key, 0x01)})
	}
	switch len(key) {
	case 8, 16, 24:
		tries = append(tries, try{KCVDESZero, kcvDESFull(key)})
	}
	for _, t := range tries {
		if t.full != nil && len(want) <= len(t.full) && subtle.ConstantTimeCompare(t.full[:len(want)], want) == 1 {
			return t.m
		}
	}
	return ""
}

func kcvAES(key []byte, fill byte) []byte { return kcvAESFull(key, fill)[:3] }

func kcvAESFull(key []byte, fill byte) []byte {
	b, err := aes.NewCipher(key)
	if err != nil {
		return nil
	}
	in := make([]byte, 16)
	for i := range in {
		in[i] = fill
	}
	out := make([]byte, 16)
	b.Encrypt(out, in)
	return out
}

func kcvDES(key []byte) []byte {
	if f := kcvDESFull(key); f != nil {
		return f[:3]
	}
	return nil
}

func kcvDESFull(key []byte) []byte {
	b, err := desCipher(key)
	if err != nil {
		return nil
	}
	out := make([]byte, 8)
	b.Encrypt(out, make([]byte, 8))
	return out
}

// desCipher builds single DES (8 bytes), two-key (16) or three-key (24)
// triple DES.
func desCipher(key []byte) (cipher.Block, error) {
	switch len(key) {
	case 8:
		return des.NewCipher(key)
	case 16:
		k := make([]byte, 24)
		copy(k, key)
		copy(k[16:], key[:8])
		defer clear(k)
		return des.NewTripleDESCipher(k)
	case 24:
		return des.NewTripleDESCipher(key)
	}
	return nil, fmt.Errorf("DES key must be 8, 16 or 24 bytes, not %d", len(key))
}
