package globalplatform

import (
	"bytes"
	"encoding/hex"
	"strings"
	"testing"
)

func hx(t testing.TB, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(strings.ReplaceAll(s, " ", ""))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// SGP.11 v4.2.2 PUTKEY_SCP81: 80 D8 00 81 {L} KVN 85 11 10 <PSK enc> 03 KCV
// 88 11 10 <DEK enc> 03 KCV 00, with NEW_SCP81_PSK and PSK_DEK of Annex B.
func TestPutKeySGP11Template(t *testing.T) {
	psk := hx(t, "1894D83C1FBF38279276B70F8F026116")
	newDEK := hx(t, "01020304050607080102030405060708")
	dek := hx(t, "7691be035e5020a8ac6e618529f9a0dc") // lab KVN 40 DEK (KID 02)
	a, err := BuildPutKey(&PutKeyRequest{
		NewKVN: 0x41, FirstKID: 0x01, DEK: dek,
		Keys: []PutKeyComponent{{Type: KeyTypePSKTLS, Value: psk}, {Type: KeyTypeAES, Value: newDEK}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(a, hx(t, "80D80081 2F 41 85 11 10")) {
		t.Fatalf("header % X", a[:10])
	}
	if a[len(a)-1] != 0x00 || len(a) != 5+0x2F+1 {
		t.Fatalf("length %d", len(a))
	}
	p, err := ParsePutKey(a)
	if err != nil {
		t.Fatal(err)
	}
	if p.NewKVN != 0x41 || p.P2 != 0x81 || len(p.Keys) != 2 {
		t.Fatalf("%+v", p)
	}
	k := p.Keys[0]
	clearPSK, err := DecryptKeyCBCZeroIV(dek, k.Ciphered)
	if err != nil || !bytes.Equal(clearPSK[:k.KeyLength], psk) {
		t.Fatalf("PSK does not decrypt: %X", clearPSK)
	}
	// KCV = SHA-1(PSK)[0:3].
	if !bytes.Equal(k.KCV, KCVPSK(psk)) || hex.EncodeToString(KCVPSK(psk)) != "c55b06" {
		t.Fatalf("PSK KCV %X", k.KCV)
	}
	d := p.Keys[1]
	clearDEK, _ := DecryptKeyCBCZeroIV(dek, d.Ciphered)
	kcv, _ := KCVAES(newDEK)
	if !bytes.Contains(a, hx(t, "88 11 10")) || d.KeyLength != 16 {
		t.Fatalf("AES component not '88 11 10': % X", a)
	}
	if d.Type != KeyTypeAES || !bytes.Equal(clearDEK, newDEK) || !bytes.Equal(d.KCV, kcv) {
		t.Fatalf("DEK entry %+v", d)
	}
}

func TestPutKeyPadsShortPSKWithRandom(t *testing.T) {
	dek := hx(t, "7691be035e5020a8ac6e618529f9a0dc")
	psk := hx(t, "00112233445566778899")
	a, err := BuildPutKey(&PutKeyRequest{
		NewKVN: 0x41, FirstKID: 0x01, DEK: dek, Rand: bytes.NewReader(bytes.Repeat([]byte{0xEE}, 6)),
		Keys: []PutKeyComponent{{Type: KeyTypePSKTLS, Value: psk}},
	})
	if err != nil {
		t.Fatal(err)
	}
	// One key: P2 without b8.
	if a[3] != 0x01 || !bytes.HasPrefix(a[5:], hx(t, "41 85 11 0A")) {
		t.Fatalf("% X", a)
	}
	p, _ := ParsePutKey(a)
	c, _ := DecryptKeyCBCZeroIV(dek, p.Keys[0].Ciphered)
	if !bytes.Equal(c, append(psk, bytes.Repeat([]byte{0xEE}, 6)...)) {
		t.Fatalf("%X", c)
	}
}

func TestPutKeyLongLengths(t *testing.T) {
	// 128 bytes: one-byte '80' in the Amendment B coding; 129: '81 81'.
	if b := appendGPLength(nil, 128); !bytes.Equal(b, []byte{0x80}) {
		t.Fatalf("%X", b)
	}
	if b := appendGPLength(nil, 129); !bytes.Equal(b, []byte{0x81, 0x81}) {
		t.Fatalf("%X", b)
	}
	if b := appendGPLength(nil, 0x100); !bytes.Equal(b, []byte{0x82, 0x01, 0x00}) {
		t.Fatalf("%X", b)
	}
}

func TestPutKeyRejects(t *testing.T) {
	dek := make([]byte, 16)
	for _, r := range []*PutKeyRequest{
		{FirstKID: 1, DEK: dek},
		{FirstKID: 0, DEK: dek, Keys: []PutKeyComponent{{Type: KeyTypeAES, Value: dek}}},
		{FirstKID: 1, DEK: dek[:5], Keys: []PutKeyComponent{{Type: KeyTypeAES, Value: dek}}},
		{FirstKID: 1, DEK: dek, Keys: []PutKeyComponent{{Type: 0x80, Value: dek}}},
		{FirstKID: 1, DEK: dek, Keys: []PutKeyComponent{{Type: KeyTypeAES, Value: dek[:10]}}},
	} {
		if _, err := BuildPutKey(r); err == nil {
			t.Errorf("accepted %+v", r)
		}
	}
	if _, err := ParsePutKey(hx(t, "80D80081 05 41 85 11 10 00")); err == nil {
		t.Error("truncated PUT KEY parsed")
	}
}
