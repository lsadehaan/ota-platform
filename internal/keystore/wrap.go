package keystore

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/des"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
)

// KeyWrapper is the key store's master key (KEK): it encrypts card key values
// for storage (envelope encryption) and decrypts them for use. The software
// implementation holds an AES-256 key in memory; an HSM implementation keeps
// the master key inside the HSM and registers itself with RegisterWrapper.
//
// aad binds a wrapped value to the row it belongs to (card, KVN, KID, key
// type): a value copied to another row does not decrypt.
type KeyWrapper interface {
	// KeyID names the master key; it is stored with every wrapped value so
	// that a later master key can be introduced without guessing.
	KeyID() string
	Wrap(plaintext, aad []byte) ([]byte, error)
	Unwrap(keyID string, wrapped, aad []byte) ([]byte, error)
}

// TransportUnwrapper decrypts key values that arrive encrypted under a
// transport key agreed with the card vendor (the key files of a SIM order).
type TransportUnwrapper interface {
	UnwrapTransport(ref, alg string, ciphertext []byte) ([]byte, error)
}

// Transport algorithms: block-cipher encryption of the key value without
// padding (the value is a whole number of blocks).
const (
	TransportAESECB  = "aes-ecb"
	TransportAESCBC  = "aes-cbc"  // zero IV
	TransportDES3ECB = "3des-ecb" // 2- or 3-key
	TransportDES3CBC = "3des-cbc" // zero IV
)

// ErrWrongMasterKey is returned when a value was wrapped under another master key.
var ErrWrongMasterKey = errors.New("keystore: value is wrapped under another master key")

// ErrUnwrap is returned when a wrapped value fails authentication: it was
// altered or belongs to another row.
var ErrUnwrap = errors.New("keystore: wrapped key failed authentication")

// SoftwareWrapper is the software KeyWrapper: AES-256-GCM under a master key
// held in process memory, a fresh 96-bit nonce per value. Wrapped format:
// nonce (12) || ciphertext || tag (16).
type SoftwareWrapper struct {
	id   string
	aead cipher.AEAD
}

// NewSoftwareWrapper creates the software wrapper from a 32-byte master key.
// The key ID is "sw:" and the first 4 bytes of SHA-256 over a fixed label and
// the key (a fingerprint, not the key).
func NewSoftwareWrapper(masterKey []byte) (*SoftwareWrapper, error) {
	if len(masterKey) != 32 {
		return nil, fmt.Errorf("keystore: the master key must be 32 bytes (AES-256), got %d", len(masterKey))
	}
	b, err := aes.NewCipher(masterKey)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(b)
	if err != nil {
		return nil, err
	}
	h := sha256.New()
	h.Write([]byte("ota-keystore master key id\x00"))
	h.Write(masterKey)
	return &SoftwareWrapper{id: "sw:" + hex.EncodeToString(h.Sum(nil)[:4]), aead: aead}, nil
}

// KeyID implements KeyWrapper.
func (w *SoftwareWrapper) KeyID() string { return w.id }

// Wrap implements KeyWrapper.
func (w *SoftwareWrapper) Wrap(plaintext, aad []byte) ([]byte, error) {
	nonce := make([]byte, w.aead.NonceSize(), w.aead.NonceSize()+len(plaintext)+w.aead.Overhead())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return w.aead.Seal(nonce, nonce, plaintext, aad), nil
}

// Unwrap implements KeyWrapper.
func (w *SoftwareWrapper) Unwrap(keyID string, wrapped, aad []byte) ([]byte, error) {
	if keyID != w.id {
		return nil, ErrWrongMasterKey
	}
	n := w.aead.NonceSize()
	if len(wrapped) < n+w.aead.Overhead() {
		return nil, ErrUnwrap
	}
	pt, err := w.aead.Open(nil, wrapped[:n], wrapped[n:], aad)
	if err != nil {
		return nil, ErrUnwrap
	}
	return pt, nil
}

// TransportKeys is the software TransportUnwrapper: named transport keys
// held in memory (OTA_KEYSTORE_TRANSPORT_KEYS_FILE).
type TransportKeys map[string][]byte

// UnwrapTransport implements TransportUnwrapper.
func (t TransportKeys) UnwrapTransport(ref, alg string, ct []byte) ([]byte, error) {
	k, ok := t[ref]
	if !ok {
		return nil, fmt.Errorf("unknown transport key %q", ref)
	}
	var b cipher.Block
	var err error
	cbc := false
	switch alg {
	case TransportAESECB, TransportAESCBC:
		b, err = aes.NewCipher(k)
		cbc = alg == TransportAESCBC
	case TransportDES3ECB, TransportDES3CBC:
		b, err = newDES3(k)
		cbc = alg == TransportDES3CBC
	default:
		return nil, fmt.Errorf("unknown transport algorithm %q (aes-ecb, aes-cbc, 3des-ecb, 3des-cbc)", alg)
	}
	if err != nil {
		return nil, fmt.Errorf("transport key %q: %w", ref, err)
	}
	bs := b.BlockSize()
	if len(ct) == 0 || len(ct)%bs != 0 {
		return nil, fmt.Errorf("ciphertext of %d bytes is not a whole number of %d-byte blocks", len(ct), bs)
	}
	out := make([]byte, len(ct))
	if cbc {
		cipher.NewCBCDecrypter(b, make([]byte, bs)).CryptBlocks(out, ct)
	} else {
		for i := 0; i < len(ct); i += bs {
			b.Decrypt(out[i:i+bs], ct[i:i+bs])
		}
	}
	return out, nil
}

// newDES3 accepts 16-byte (2-key) and 24-byte (3-key) triple-DES keys.
func newDES3(k []byte) (cipher.Block, error) {
	switch len(k) {
	case 16:
		k3 := make([]byte, 24)
		copy(k3, k)
		copy(k3[16:], k[:8])
		defer clear(k3)
		return des.NewTripleDESCipher(k3)
	case 24:
		return des.NewTripleDESCipher(k)
	case 8:
		return des.NewCipher(k)
	}
	return nil, fmt.Errorf("a DES key has 8, 16 or 24 bytes, got %d", len(k))
}

// WrapperFactory builds a KeyWrapper for a named backend (HSM packages
// register theirs from init).
type WrapperFactory func(cfg Config) (KeyWrapper, error)

var (
	wrapMu        sync.RWMutex
	wrapFactories = map[string]WrapperFactory{}
)

// RegisterWrapper registers a named master-key backend.
func RegisterWrapper(name string, f WrapperFactory) {
	wrapMu.Lock()
	defer wrapMu.Unlock()
	wrapFactories[name] = f
}

// BuildWrapper returns the configured master-key backend; "software" (the
// default) needs Config.MasterKey.
func BuildWrapper(cfg Config) (KeyWrapper, error) {
	if cfg.Wrapper == "" || cfg.Wrapper == "software" {
		if len(cfg.MasterKey) == 0 {
			return nil, errors.New("keystore: no master key: set OTA_KEYSTORE_MASTER_KEY (64 hex digits) or OTA_KEYSTORE_MASTER_KEY_FILE")
		}
		return NewSoftwareWrapper(cfg.MasterKey)
	}
	wrapMu.RLock()
	f, ok := wrapFactories[cfg.Wrapper]
	wrapMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("keystore: unknown master key backend %q", cfg.Wrapper)
	}
	return f(cfg)
}
