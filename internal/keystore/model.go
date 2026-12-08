package keystore

import (
	"bytes"
	"crypto/aes"
	"crypto/sha1" //nolint:gosec // SHA-1 is the PSK check value of GPCS Amendment B 3.8, not a security function here
	"encoding/binary"
	"fmt"

	"github.com/google/uuid"
)

// Key types: what a key is for in the card's security domain.
const (
	TypeKIc = "scp80_kic" // SCP80 ciphering key (KIc), KID 1 of a key set
	TypeKID = "scp80_kid" // SCP80 MAC/signature key (KID), KID 2
	TypeKIK = "scp80_kik" // SCP80 key-encryption key (KIK / DEK), KID 3
	TypePSK = "scp81_psk" // SCP81 TLS pre-shared key, GP key type '85'
	TypeDEK = "scp81_dek" // SCP81 AES data-encryption key, GP key type '88'
)

// Key usages.
const (
	UsageEnc = "enc"
	UsageMAC = "mac"
	UsageDEK = "dek"
	UsagePSK = "psk"
)

// Algorithms. "des" covers single, 2-key and 3-key DES (8, 16, 24 bytes),
// matching the profile's "DES" algorithm.
const (
	AlgDES = "des"
	AlgAES = "aes"
	AlgPSK = "psk"
)

// Key check value methods.
const (
	KCVAESZero = "aes_zero" // AES-ECB of 16 zero bytes, first 3 bytes
	KCVAES01   = "aes_01"   // AES-ECB of 16 '01' bytes, first 3 (GPCS Amendment D)
	KCVDESZero = "des_zero" // (3)DES-ECB of 8 zero bytes, first 3
	KCVSHA1    = "sha1"     // SHA-1 of the key, first 3 (Amendment B 3.8, PSK)
)

// Key statuses.
const (
	StatusActive  = "active"
	StatusPending = "pending" // loaded here, not yet on the card (key rotation)
	StatusRetired = "retired"
)

// SCP80 key identifiers within a key set (TS 102 225 key set: KIc, KID, KIK).
const (
	KIDKIc = 1
	KIDKID = 2
	KIDKIK = 3
)

type typeSpec struct {
	usage string
	algs  []string
}

var typeSpecs = map[string]typeSpec{
	TypeKIc: {UsageEnc, []string{AlgDES, AlgAES}},
	TypeKID: {UsageMAC, []string{AlgDES, AlgAES}},
	TypeKIK: {UsageDEK, []string{AlgDES, AlgAES}},
	TypePSK: {UsagePSK, []string{AlgPSK}},
	TypeDEK: {UsageDEK, []string{AlgAES}},
}

// GPKeyType returns the GlobalPlatform key type byte of an algorithm
// ('80' DES, '88' AES, '85' TLS PSK).
func GPKeyType(alg string) byte {
	switch alg {
	case AlgAES:
		return 0x88
	case AlgPSK:
		return 0x85
	}
	return 0x80
}

// checkKeyShape validates type, usage, algorithm and length, filling the
// defaults (usage from the type; algorithm when the type allows only one).
func checkKeyShape(typ string, usage, alg *string, length int) error {
	spec, ok := typeSpecs[typ]
	if !ok {
		return fmt.Errorf("type must be one of scp80_kic, scp80_kid, scp80_kik, scp81_psk, scp81_dek")
	}
	if *usage == "" {
		*usage = spec.usage
	} else if *usage != spec.usage {
		return fmt.Errorf("a %s key has usage %s, not %s", typ, spec.usage, *usage)
	}
	if *alg == "" && len(spec.algs) == 1 {
		*alg = spec.algs[0]
	}
	if *alg == "" {
		return fmt.Errorf("algorithm is required for a %s key (des or aes)", typ)
	}
	okAlg := false
	for _, a := range spec.algs {
		okAlg = okAlg || a == *alg
	}
	if !okAlg {
		return fmt.Errorf("a %s key cannot use algorithm %q", typ, *alg)
	}
	switch *alg {
	case AlgDES:
		if length != 8 && length != 16 && length != 24 {
			return fmt.Errorf("a DES key has 8, 16 or 24 bytes, got %d", length)
		}
	case AlgAES:
		if length != 16 && length != 24 && length != 32 {
			return fmt.Errorf("an AES key has 16, 24 or 32 bytes, got %d", length)
		}
	case AlgPSK:
		if length < 16 || length > 64 {
			return fmt.Errorf("a TLS PSK has 16 to 64 bytes, got %d", length)
		}
	}
	return nil
}

// KCV computes a key check value with method m.
func KCV(m string, key []byte) ([]byte, error) {
	switch m {
	case KCVAESZero, KCVAES01:
		b, err := aes.NewCipher(key)
		if err != nil {
			return nil, err
		}
		in := make([]byte, aes.BlockSize)
		if m == KCVAES01 {
			for i := range in {
				in[i] = 0x01
			}
		}
		out := make([]byte, aes.BlockSize)
		b.Encrypt(out, in)
		return out[:3], nil
	case KCVDESZero:
		b, err := newDES3(key)
		if err != nil {
			return nil, err
		}
		out := make([]byte, 8)
		b.Encrypt(out, make([]byte, 8))
		return out[:3], nil
	case KCVSHA1:
		h := sha1.Sum(key) //nolint:gosec // check value, see import
		return h[:3], nil
	}
	return nil, fmt.Errorf("unknown KCV method %q", m)
}

// kcvMethods lists the methods tried for a received KCV of an algorithm, the
// first being the one used when the KCV is computed here.
func kcvMethods(alg string) []string {
	switch alg {
	case AlgAES:
		return []string{KCVAES01, KCVAESZero}
	case AlgDES:
		return []string{KCVDESZero}
	}
	return []string{KCVSHA1}
}

// checkKCV verifies a received KCV (any method allowed for the algorithm,
// or the named one) and returns the method that matched; with no KCV it
// computes one with the algorithm's default method.
func checkKCV(alg, method string, kcv, key []byte) (value []byte, m, source string, err error) {
	methods := kcvMethods(alg)
	if method != "" {
		ok := false
		for _, x := range methods {
			ok = ok || x == method
		}
		if !ok {
			return nil, "", "", fmt.Errorf("KCV method %q does not apply to %s keys", method, alg)
		}
		methods = []string{method}
	}
	if len(kcv) == 0 {
		v, err := KCV(methods[0], key)
		return v, methods[0], "computed", err
	}
	if len(kcv) != 3 {
		return nil, "", "", fmt.Errorf("a KCV has 3 bytes, got %d", len(kcv))
	}
	for _, x := range methods {
		v, err := KCV(x, key)
		if err != nil {
			return nil, "", "", err
		}
		if bytes.Equal(v, kcv) {
			return v, x, "received", nil
		}
	}
	return nil, "", "", fmt.Errorf("KCV mismatch")
}

// aad is the additional authenticated data of a wrapped key: a version
// label, the card ID, KVN, KID and key type. A value copied to another row
// fails to unwrap.
func aad(cardID uuid.UUID, kvn, kid byte, typ string) []byte {
	b := make([]byte, 0, 16+16+2+2+len(typ))
	b = append(b, "ota-keystore/v1\x00"...)
	b = append(b, cardID[:]...)
	b = append(b, kvn, kid)
	b = binary.BigEndian.AppendUint16(b, uint16(len(typ)))
	return append(b, typ...)
}
