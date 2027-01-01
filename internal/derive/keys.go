package derive

import (
	"context"
	"crypto"
	"crypto/aes"
	"crypto/cipher"
	"crypto/des" //nolint:gosec // triple DES: existing operator master keys
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/subtle"
	"errors"
	"fmt"
	"hash"
)

// Master key algorithms (master_keys.algorithm). A key does only the
// operations of its algorithm: an AES key no HMAC, an HMAC key no AES.
const (
	AlgAES  = "aes"  // AES-128, -192, -256: ECB and CBC encryption, CMAC
	AlgDES  = "des"  // triple DES with 2 or 3 keys: ECB and CBC encryption
	AlgHMAC = "hmac" // 16 to 64 bytes: HMAC-SHA-256 and -384, HKDF
)

// Mode is a block cipher mode, encryption only, no padding.
type Mode int

// Modes.
const (
	ECB Mode = iota
	CBC
)

// Hash names.
const (
	SHA256 = "sha256"
	SHA384 = "sha384"
)

func hashOf(name string) (func() hash.Hash, int, error) {
	switch name {
	case SHA256:
		return sha256.New, crypto.SHA256.Size(), nil
	case SHA384:
		return sha512.New384, crypto.SHA384.Size(), nil
	}
	return nil, 0, fmt.Errorf("unknown hash %q (sha256, sha384)", name)
}

// ErrNotSupported is returned by a provider that cannot do an operation
// without giving the key out.
var ErrNotSupported = errors.New("the provider of this master key cannot do this operation without releasing the key")

// MasterKey is a master key a script works with. An HSM does each of these
// operations inside; no method returns the key. Close ends the use.
type MasterKey interface {
	Algorithm() string
	// Encrypt ciphers whole blocks with the key's algorithm (aes, des).
	Encrypt(ctx context.Context, mode Mode, iv, data []byte) ([]byte, error)
	// CMAC is AES-CMAC, 16 bytes (aes).
	CMAC(ctx context.Context, data []byte) ([]byte, error)
	// HMAC is HMAC with SHA-256 or SHA-384 (hmac).
	HMAC(ctx context.Context, hash string, data []byte) ([]byte, error)
	// HKDFExtract is HMAC(salt, key): the key is the message (hmac).
	HKDFExtract(ctx context.Context, hash string, salt []byte) ([]byte, error)
	Close()
}

// SoftKey is a key in the engine's memory: a master key of the software
// provider, or a value a script has derived and uses as a key.
type SoftKey struct {
	alg string // "" for a derived value: any algorithm its length allows
	key []byte
}

// NewSoftKey takes over key; Close wipes it.
func NewSoftKey(alg string, key []byte) (*SoftKey, error) {
	if err := CheckKey(alg, key); err != nil {
		return nil, err
	}
	return &SoftKey{alg: alg, key: key}, nil
}

// CheckKey checks length and, for triple DES, that the halves differ: equal
// ones make it single DES.
func CheckKey(alg string, key []byte) error {
	n := len(key)
	switch alg {
	case AlgAES:
		if n != 16 && n != 24 && n != 32 {
			return fmt.Errorf("an AES master key has 16, 24 or 32 bytes, got %d", n)
		}
	case AlgDES:
		if n != 16 && n != 24 {
			return fmt.Errorf("a triple DES master key has 16 or 24 bytes, got %d", n)
		}
		if sameDES(key[:8], key[8:16]) || n == 24 && sameDES(key[8:16], key[16:24]) {
			return errors.New("the parts of a triple DES master key must differ")
		}
	case AlgHMAC:
		if n < 16 || n > 64 {
			return fmt.Errorf("an HMAC master key has 16 to 64 bytes, got %d", n)
		}
	default:
		return fmt.Errorf("algorithm must be aes, des or hmac")
	}
	return nil
}

// sameDES compares two DES keys without their parity bits.
func sameDES(a, b []byte) bool {
	var d byte
	for i := range a {
		d |= (a[i] ^ b[i]) & 0xFE
	}
	return d == 0
}

// Algorithm implements MasterKey.
func (k *SoftKey) Algorithm() string { return k.alg }

// Close wipes the key.
func (k *SoftKey) Close() { clear(k.key) }

func (k *SoftKey) block(alg string) (cipher.Block, error) {
	if alg == AlgAES {
		return aes.NewCipher(k.key)
	}
	switch len(k.key) {
	case 16:
		k3 := make([]byte, 24)
		defer clear(k3)
		copy(k3, k.key)
		copy(k3[16:], k.key[:8])
		return des.NewTripleDESCipher(k3) //nolint:gosec // see import
	case 24:
		return des.NewTripleDESCipher(k.key) //nolint:gosec // see import
	}
	return nil, fmt.Errorf("a triple DES key has 16 or 24 bytes, got %d", len(k.key))
}

// Encrypt implements MasterKey.
func (k *SoftKey) Encrypt(_ context.Context, mode Mode, iv, data []byte) ([]byte, error) {
	return k.encrypt(k.alg, mode, iv, data)
}

func (k *SoftKey) encrypt(alg string, mode Mode, iv, data []byte) ([]byte, error) {
	b, err := k.block(alg)
	if err != nil {
		return nil, err
	}
	out := make([]byte, len(data))
	if mode == CBC {
		cipher.NewCBCEncrypter(b, iv).CryptBlocks(out, data)
		return out, nil
	}
	for i := 0; i < len(data); i += b.BlockSize() {
		b.Encrypt(out[i:], data[i:])
	}
	return out, nil
}

// CMAC implements MasterKey: AES-CMAC (RFC 4493, SP 800-38B).
func (k *SoftKey) CMAC(_ context.Context, data []byte) ([]byte, error) {
	b, err := aes.NewCipher(k.key)
	if err != nil {
		return nil, err
	}
	sub := make([]byte, aes.BlockSize)
	b.Encrypt(sub, sub)
	defer clear(sub)
	double(sub) // K1
	n := len(data)
	last := make([]byte, aes.BlockSize)
	full := n > 0 && n%aes.BlockSize == 0
	head := n - n%aes.BlockSize
	if full {
		head -= aes.BlockSize
	}
	copy(last, data[head:])
	if !full {
		last[n-head] = 0x80
		double(sub) // K2
	}
	x := make([]byte, aes.BlockSize)
	for i := 0; i < head; i += aes.BlockSize {
		xorInto(x, data[i:i+aes.BlockSize])
		b.Encrypt(x, x)
	}
	xorInto(x, last)
	xorInto(x, sub)
	b.Encrypt(x, x)
	return x, nil
}

func double(b []byte) {
	carry := b[0] >> 7
	for i := range b {
		b[i] <<= 1
		if i+1 < len(b) {
			b[i] |= b[i+1] >> 7
		}
	}
	b[len(b)-1] ^= carry * 0x87
}

func xorInto(dst, src []byte) {
	for i := range src {
		dst[i] ^= src[i]
	}
}

// HMAC implements MasterKey.
func (k *SoftKey) HMAC(_ context.Context, name string, data []byte) ([]byte, error) {
	h, _, err := hashOf(name)
	if err != nil {
		return nil, err
	}
	m := hmac.New(h, k.key)
	m.Write(data)
	return m.Sum(nil), nil
}

// HKDFExtract implements MasterKey.
func (k *SoftKey) HKDFExtract(_ context.Context, name string, salt []byte) ([]byte, error) {
	h, _, err := hashOf(name)
	if err != nil {
		return nil, err
	}
	return hkdf.Extract(h, k.key, salt)
}

// KCV methods of master keys. AES and triple DES use those of the card keys.
const (
	KCVAES01      = "aes_01"
	KCVAESZero    = "aes_zero"
	KCVDESZero    = "des_zero"
	KCVHMACSHA256 = "hmac_sha256" // HMAC-SHA-256 over 16 zero bytes, first 3
)

// KCVMethods lists the check value methods of an algorithm, the default first.
func KCVMethods(alg string) []string {
	switch alg {
	case AlgAES:
		return []string{KCVAES01, KCVAESZero}
	case AlgDES:
		return []string{KCVDESZero}
	case AlgHMAC:
		return []string{KCVHMACSHA256}
	}
	return nil
}

// KCV computes a check value with the key itself, so it also works for a key
// in an HSM.
func KCV(ctx context.Context, k MasterKey, method string) ([]byte, error) {
	in := make([]byte, 16)
	var out []byte
	var err error
	switch method {
	case KCVAES01:
		for i := range in {
			in[i] = 1
		}
		out, err = k.Encrypt(ctx, ECB, nil, in)
	case KCVAESZero:
		out, err = k.Encrypt(ctx, ECB, nil, in)
	case KCVDESZero:
		out, err = k.Encrypt(ctx, ECB, nil, in[:8])
	case KCVHMACSHA256:
		out, err = k.HMAC(ctx, SHA256, in)
	default:
		return nil, fmt.Errorf("unknown KCV method %q", method)
	}
	if err != nil {
		return nil, err
	}
	if len(out) < 3 {
		return nil, errors.New("the key provider returned a short result")
	}
	return out[:3:3], nil
}

// equalBytes compares in constant time for a given length.
func equalBytes(a, b []byte) bool { return subtle.ConstantTimeCompare(a, b) == 1 }
