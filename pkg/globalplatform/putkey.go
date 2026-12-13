package globalplatform

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/des" //nolint:gosec // GP key type '80' is (triple) DES by definition
	"crypto/rand"
	"crypto/sha1" //nolint:gosec // GP Amendment B 3.8 defines the PSK KCV on SHA-1.
	"errors"
	"fmt"
	"io"
)

// INSPutKey is the GlobalPlatform PUT KEY instruction (GPCS 11.8).
const INSPutKey = 0xD8

// Key types (GPCS table 11-16 and Amendment B 3.8.1).
const (
	KeyTypeDES    = 0x80
	KeyTypeAES    = 0x88
	KeyTypePSKTLS = 0x85
)

// PutKeyComponent is one key of a PUT KEY data field, in clear.
type PutKeyComponent struct {
	Type  byte   // KeyTypeDES, KeyTypeAES or KeyTypePSKTLS
	Value []byte // clear key value (never logged)
}

// PutKeyRequest describes a PUT KEY command for keys of one key version.
type PutKeyRequest struct {
	// OldKVN is P1: 0 to create a new key set, otherwise the version to
	// replace.
	OldKVN byte
	// NewKVN is the first data byte.
	NewKVN byte
	// FirstKID is the key identifier of the first key; P2 = FirstKID with b8
	// set when there is more than one key.
	FirstKID byte
	Keys     []PutKeyComponent
	// DEK is the data encryption key of the secure channel protecting the
	// command: for SCP81 the DEK of the key set used for the TLS session
	// (same KVN, KID + 1); an AES key.
	DEK []byte
	// Cipher, when set, ciphers a clear key value (whole blocks) instead of
	// DEK: the hook for HSM backends that do not release the DEK, and for a
	// DES DEK (CipherDES3ECB).
	Cipher func(clearKey []byte) ([]byte, error)
	// Rand supplies the padding bytes of PSK keys (Amendment B 3.8: "random
	// bytes"); nil uses crypto/rand.
	Rand io.Reader
}

// BuildPutKey returns the PUT KEY C-APDU (case 4, Le = '00'):
//
//	80 D8 P1 P2 Lc KVN { key type | L(key data) | [L(key) for '85'] | E(DEK, key) | 03 | KCV }... 00
//
// AES keys follow GPCS Amendment D (length of the key data, length of the
// key, the key ciphered with AES-CBC and a zero ICV, KCV = first three bytes
// of AES(key, 16 x '01')): '88 11 10 <16 bytes>'. PSK TLS keys follow Amendment B 3.8.1 (length of the key data,
// length of the clear PSK, the PSK padded with random bytes to a block and
// ciphered the same way, KCV = first three bytes of SHA-1(PSK)). This
// matches SGP.11 v4.2.2 PUTKEY_SCP81.
func BuildPutKey(req *PutKeyRequest) ([]byte, error) {
	if len(req.Keys) == 0 {
		return nil, errors.New("globalplatform: PUT KEY without keys")
	}
	if req.FirstKID == 0 || req.FirstKID > 0x7F {
		return nil, fmt.Errorf("globalplatform: key identifier %02X", req.FirstKID)
	}
	encrypt := req.Cipher
	if encrypt == nil {
		block, err := aes.NewCipher(req.DEK)
		if err != nil {
			return nil, fmt.Errorf("globalplatform: DEK: %w", err)
		}
		encrypt = func(in []byte) ([]byte, error) { return encryptCBCZeroIV(block, in), nil }
	}
	rnd := req.Rand
	if rnd == nil {
		rnd = rand.Reader
	}
	data := []byte{req.NewKVN}
	for i, k := range req.Keys {
		switch k.Type {
		case KeyTypeDES:
			// GPCS 11.8.2.3: '80' L(key data) E(DEK, key) '03' KCV.
			if len(k.Value) != 16 && len(k.Value) != 24 {
				return nil, fmt.Errorf("globalplatform: key %d: DES key of %d bytes", i+1, len(k.Value))
			}
			if req.Cipher == nil && len(k.Value)%aes.BlockSize != 0 {
				return nil, fmt.Errorf("globalplatform: key %d: a %d-byte DES key cannot be ciphered with an AES DEK", i+1, len(k.Value))
			}
			ct, err := encrypt(k.Value)
			if err != nil {
				return nil, fmt.Errorf("globalplatform: key %d: %w", i+1, err)
			}
			kcv, err := KCVDES(k.Value)
			if err != nil {
				return nil, err
			}
			data = append(data, KeyTypeDES)
			data = appendGPLength(data, len(ct))
			data = append(data, ct...)
			data = append(data, 0x03)
			data = append(data, kcv...)
		case KeyTypeAES:
			// AES-192 would need padding the specifications do not define
			// for PUT KEY; 16 and 32 byte keys only.
			if len(k.Value) != 16 && len(k.Value) != 32 {
				return nil, fmt.Errorf("globalplatform: key %d: AES key of %d bytes", i+1, len(k.Value))
			}
			ct, err := encrypt(k.Value)
			if err != nil {
				return nil, fmt.Errorf("globalplatform: key %d: %w", i+1, err)
			}
			kcv, err := KCVAES(k.Value)
			if err != nil {
				return nil, err
			}
			data = append(data, KeyTypeAES)
			data = appendGPLength(data, 1+len(ct))
			data = append(data, byte(len(k.Value)))
			data = append(data, ct...)
			data = append(data, 0x03)
			data = append(data, kcv...)
		case KeyTypePSKTLS:
			if len(k.Value) == 0 || len(k.Value) > 0xFFFF {
				return nil, fmt.Errorf("globalplatform: key %d: PSK of %d bytes", i+1, len(k.Value))
			}
			padded := make([]byte, (len(k.Value)+aes.BlockSize-1)/aes.BlockSize*aes.BlockSize)
			copy(padded, k.Value)
			if _, err := io.ReadFull(rnd, padded[len(k.Value):]); err != nil {
				return nil, fmt.Errorf("globalplatform: padding: %w", err)
			}
			ct, err := encrypt(padded)
			clear(padded)
			if err != nil {
				return nil, fmt.Errorf("globalplatform: key %d: %w", i+1, err)
			}
			var kd []byte
			kd = appendGPLength(kd, len(k.Value))
			kd = append(kd, ct...)
			data = append(data, KeyTypePSKTLS)
			data = appendGPLength(data, len(kd))
			data = append(data, kd...)
			data = append(data, 0x03)
			data = append(data, KCVPSK(k.Value)...)
		default:
			return nil, fmt.Errorf("globalplatform: key %d: unsupported key type %02X", i+1, k.Type)
		}
	}
	if len(data) > 255 {
		return nil, fmt.Errorf("globalplatform: PUT KEY data of %d bytes", len(data))
	}
	p2 := req.FirstKID
	if len(req.Keys) > 1 {
		p2 |= 0x80
	}
	apdu := []byte{CLAGlobalPlatform, INSPutKey, req.OldKVN, p2, byte(len(data))}
	apdu = append(apdu, data...)
	return append(apdu, 0x00), nil
}

// KCVPSK is the key check value of a PSK TLS key: the three most significant
// bytes of SHA-1 over the clear PSK (Amendment B 3.8).
func KCVPSK(psk []byte) []byte {
	d := sha1.Sum(psk) //nolint:gosec // specified by Amendment B 3.8
	return d[:3]
}

// KCVDES is the key check value of a (triple) DES key: the first three
// bytes of the key ciphering 8 zero bytes (GPCS 11.1.11).
func KCVDES(key []byte) ([]byte, error) {
	b, err := des3(key)
	if err != nil {
		return nil, err
	}
	out := make([]byte, des.BlockSize)
	b.Encrypt(out, make([]byte, des.BlockSize))
	return out[:3], nil
}

// des3 is triple DES with a 16-byte (K1 K2 K1) or 24-byte key.
func des3(key []byte) (cipher.Block, error) {
	switch len(key) {
	case 16:
		k := append(append([]byte{}, key...), key[:8]...)
		defer clear(k)
		return des.NewTripleDESCipher(k)
	case 24:
		return des.NewTripleDESCipher(key)
	}
	return nil, fmt.Errorf("globalplatform: DES key of %d bytes", len(key))
}

// CipherDES3ECB returns a Cipher for PUT KEY under a triple DES DEK (16 or
// 24 bytes): ECB over whole 8-byte blocks, as SCP02 and the SCP80 KIK use it.
func CipherDES3ECB(dek []byte) (func([]byte) ([]byte, error), error) {
	b, err := des3(dek)
	if err != nil {
		return nil, err
	}
	return func(in []byte) ([]byte, error) {
		if len(in)%des.BlockSize != 0 {
			return nil, fmt.Errorf("globalplatform: %d bytes are not whole DES blocks", len(in))
		}
		out := make([]byte, len(in))
		for i := 0; i < len(in); i += des.BlockSize {
			b.Encrypt(out[i:], in[i:i+des.BlockSize])
		}
		return out, nil
	}, nil
}

// KCVAES is the key check value of an AES key: the first three bytes of the
// key ciphering 16 bytes of '01' (GPCS 11.1.11 / SCP03).
func KCVAES(key []byte) ([]byte, error) {
	b, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	in := make([]byte, aes.BlockSize)
	for i := range in {
		in[i] = 0x01
	}
	out := make([]byte, aes.BlockSize)
	b.Encrypt(out, in)
	return out[:3], nil
}

func encryptCBCZeroIV(b cipher.Block, in []byte) []byte {
	out := make([]byte, len(in))
	cipher.NewCBCEncrypter(b, make([]byte, aes.BlockSize)).CryptBlocks(out, in)
	return out
}

// DecryptKeyCBCZeroIV reverses the ciphering of a key component; for the
// card simulators and tests.
func DecryptKeyCBCZeroIV(dek, ct []byte) ([]byte, error) {
	b, err := aes.NewCipher(dek)
	if err != nil {
		return nil, err
	}
	if len(ct) == 0 || len(ct)%aes.BlockSize != 0 {
		return nil, fmt.Errorf("globalplatform: ciphered key of %d bytes", len(ct))
	}
	out := make([]byte, len(ct))
	cipher.NewCBCDecrypter(b, make([]byte, aes.BlockSize)).CryptBlocks(out, ct)
	return out, nil
}

// appendGPLength codes a length as Amendment B Table 3-11 does: '01'-'80',
// '81 80'-'81 FF', '82 01 00'-'82 FF FF'. Note '80' is a one-byte length of
// 128 here, unlike BER.
func appendGPLength(b []byte, l int) []byte {
	switch {
	case l <= 0x80:
		return append(b, byte(l))
	case l <= 0xFF:
		return append(b, 0x81, byte(l))
	default:
		return append(b, 0x82, byte(l>>8), byte(l))
	}
}

// PutKeyEntry is one decoded key of a PUT KEY data field.
type PutKeyEntry struct {
	Type      byte
	KeyLength int    // clear key length
	Ciphered  []byte // ciphered key value
	KCV       []byte
}

// ParsedPutKey is a decoded PUT KEY command.
type ParsedPutKey struct {
	OldKVN, P2, NewKVN byte
	Keys               []PutKeyEntry
}

// ParsePutKey decodes a PUT KEY C-APDU built by BuildPutKey (and by the
// SGP.11 templates).
func ParsePutKey(apdu []byte) (*ParsedPutKey, error) {
	if len(apdu) < 6 || apdu[0]&0xFC != 0x80 || apdu[1] != INSPutKey {
		return nil, errors.New("globalplatform: not a PUT KEY command")
	}
	lc := int(apdu[4])
	if len(apdu) != 5+lc && len(apdu) != 6+lc {
		return nil, fmt.Errorf("globalplatform: PUT KEY of %d bytes with Lc %d", len(apdu), lc)
	}
	d := apdu[5 : 5+lc]
	p := &ParsedPutKey{OldKVN: apdu[2], P2: apdu[3], NewKVN: d[0]}
	for off := 1; off < len(d); {
		t := d[off]
		off++
		l, n, err := readGPLength(d[off:])
		if err != nil {
			return nil, err
		}
		off += n
		if off+l+4 > len(d) {
			return nil, errors.New("globalplatform: PUT KEY key data truncated")
		}
		kd := d[off : off+l]
		off += l
		e := PutKeyEntry{Type: t}
		if t == KeyTypeDES {
			// '80' has the ciphered key alone: it is as long as the key.
			e.KeyLength, e.Ciphered = len(kd), kd
		} else {
			// '85' and '88' carry the clear key length before the ciphered
			// value.
			kl, kn, err := readGPLength(kd)
			if err != nil {
				return nil, err
			}
			e.KeyLength, e.Ciphered = kl, kd[kn:]
			if kl > len(e.Ciphered) {
				return nil, errors.New("globalplatform: key length exceeds the ciphered data")
			}
		}
		if d[off] != 0x03 {
			return nil, fmt.Errorf("globalplatform: KCV length %02X", d[off])
		}
		e.KCV = d[off+1 : off+4]
		off += 4
		p.Keys = append(p.Keys, e)
	}
	return p, nil
}

func readGPLength(b []byte) (int, int, error) {
	if len(b) == 0 {
		return 0, 0, errors.New("globalplatform: length missing")
	}
	switch b[0] {
	case 0x81:
		if len(b) < 2 {
			return 0, 0, errors.New("globalplatform: truncated length")
		}
		return int(b[1]), 2, nil
	case 0x82:
		if len(b) < 3 {
			return 0, 0, errors.New("globalplatform: truncated length")
		}
		return int(b[1])<<8 | int(b[2]), 3, nil
	}
	if b[0] > 0x80 {
		return 0, 0, fmt.Errorf("globalplatform: length byte %02X", b[0])
	}
	return int(b[0]), 1, nil
}
