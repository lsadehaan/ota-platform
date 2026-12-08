package gsm0348

import (
	"context"
	"encoding/hex"
	"strings"
	"testing"
)

func mapCipherMode(s string) CipherMode {
	switch strings.ToUpper(s) {
	case "TRIPLE_DES_CBC_2_KEYS":
		return Cipher3DES_CBC_2Keys
	case "TRIPLE_DES_CBC_3_KEYS":
		return Cipher3DES_CBC_3Keys
	case "AES_CBC", "AES_CMAC":
		return CipherAES_CBC
	default:
		return CipherDES_CBC
	}
}

func mustDecodeHex(t testing.TB, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(strings.ReplaceAll(s, " ", ""))
	if err != nil {
		t.Fatalf("bad hex %q: %v", s, err)
	}
	return b
}

func TestBuildCommandPacket_Structure(t *testing.T) {
	cases := []struct {
		name     string
		sp       SecurityProfile
		chl      int
		cipherBS int
	}{
		{"none", SecurityProfile{CertMode: CertNone, KIcAlgo: AlgoDES, KIDAlgo: AlgoDES}, 13, 0},
		{"rc", SecurityProfile{CertMode: CertRC, KIcAlgo: AlgoDES, KIDAlgo: AlgoDES}, 17, 0},
		{"3des cc+ciph", SecurityProfile{CertMode: CertCC, Ciphered: true, KIcAlgo: AlgoDES, KIcMode: Cipher3DES_CBC_2Keys, KIDAlgo: AlgoDES, KIDMode: Cipher3DES_CBC_2Keys}, 21, 8},
		{"aes cc+ciph", SecurityProfile{CertMode: CertCC, Ciphered: true, CounterMode: CounterReplayCheck, KIcAlgo: AlgoAES, KIDAlgo: AlgoAES}, 21, 16},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			in := &CommandPacketInput{
				TAR:          [3]byte{0xB0, 0x00, 0x10},
				Counter:      [5]byte{0, 0, 0, 0, 1},
				CipheringKey: make([]byte, 16),
				SigningKey:   make([]byte, 16),
				UserData:     []byte{0x00, 0xA4, 0x00, 0x0C, 0x02, 0x3F, 0x00},
			}
			p, err := c.sp.BuildCommandPacket(in)
			if err != nil {
				t.Fatal(err)
			}
			if cpl := int(p[0])<<8 | int(p[1]); cpl != len(p)-2 {
				t.Errorf("CPL=%d, %d bytes follow", cpl, len(p)-2)
			}
			if int(p[2]) != c.chl {
				t.Errorf("CHL=%d, want %d", p[2], c.chl)
			}
			if p[7] != 0xB0 || p[8] != 0x00 || p[9] != 0x10 {
				t.Errorf("TAR=%x", p[7:10])
			}
			if c.cipherBS > 0 && (len(p)-10)%c.cipherBS != 0 {
				t.Errorf("ciphered part %d not a multiple of %d", len(p)-10, c.cipherBS)
			}
		})
	}
}

func TestSPIEncoding(t *testing.T) {
	sp := &SecurityProfile{
		CertMode:    CertCC,
		Ciphered:    true,
		CounterMode: CounterReplayCheck,
		PoRMode:     PoRAlways,
		PoRCertMode: CertCC,
		PoRCiphered: true,
		PoRProtocol: PoRViaDeliverReport,
	}
	if b := sp.encodeSPI1(); b != 0x16 {
		t.Errorf("SPI1 = %02X, want 16", b)
	}
	if b := sp.encodeSPI2(); b != 0x19 {
		t.Errorf("SPI2 (PoR via DELIVER-REPORT) = %02X, want 19", b)
	}
	sp.PoRProtocol = PoRViaSubmit
	if b := sp.encodeSPI2(); b != 0x39 {
		t.Errorf("SPI2 (PoR via SUBMIT) = %02X, want 39", b)
	}
}

func TestKIcKIDEncoding(t *testing.T) {
	cases := []struct {
		name string
		sp   SecurityProfile
		kic  byte
		kid  byte
	}{
		{"3des2", SecurityProfile{CertMode: CertCC, Ciphered: true, KIcAlgo: AlgoDES, KIcMode: Cipher3DES_CBC_2Keys, KIcKeysetID: 3, KIDAlgo: AlgoDES, KIDMode: Cipher3DES_CBC_2Keys, KIDKeysetID: 2}, 0x35, 0x25},
		{"3des3", SecurityProfile{CertMode: CertCC, Ciphered: true, KIcAlgo: AlgoDES, KIcMode: Cipher3DES_CBC_3Keys, KIcKeysetID: 1, KIDAlgo: AlgoDES, KIDMode: Cipher3DES_CBC_3Keys, KIDKeysetID: 1}, 0x19, 0x19},
		{"aes", SecurityProfile{CertMode: CertCC, Ciphered: true, KIcAlgo: AlgoAES, KIcMode: CipherAES_CBC, KIcKeysetID: 3, KIDAlgo: AlgoAES, KIDMode: CipherAES_CBC, KIDKeysetID: 3}, 0x32, 0x32},
		{"aes mode only", SecurityProfile{CertMode: CertCC, Ciphered: true, KIcAlgo: AlgoDES, KIcMode: CipherAES_CBC, KIcKeysetID: 15, KIDAlgo: AlgoDES, KIDMode: CipherAES_CBC, KIDKeysetID: 15}, 0xF2, 0xF2},
		{"rc crc32", SecurityProfile{CertMode: CertRC, Ciphered: true, KIcAlgo: AlgoDES, KIDKeysetID: 1}, 0x01, 0x15},
		// TS 102 225 5.1: fields the SPI marks unused are zero.
		{"unused", SecurityProfile{CertMode: CertNone, KIcAlgo: AlgoAES, KIcKeysetID: 3, KIDAlgo: AlgoAES, KIDKeysetID: 3}, 0x00, 0x00},
	}
	for _, c := range cases {
		if b := c.sp.encodeKIc(); b != c.kic {
			t.Errorf("%s: KIc = %02X, want %02X", c.name, b, c.kic)
		}
		if b := c.sp.encodeKID(); b != c.kid {
			t.Errorf("%s: KID = %02X, want %02X", c.name, b, c.kid)
		}
	}
}

// RFC 4493 section 4 test vectors.
func TestAESCMAC(t *testing.T) {
	key := mustDecodeHex(t, "2b7e151628aed2a6abf7158809cf4f3c")
	msg := mustDecodeHex(t, "6bc1bee22e409f96e93d7e117393172aae2d8a571e03ac9c9eb76fac45af8e5130c81c46a35ce411e5fbc1191a0a52eff69f2445df4f9b17ad2b417be66c3710")
	cases := []struct {
		n    int
		want string
	}{
		{0, "bb1d6929e95937287fa37d129b756746"},
		{16, "070a16b46b4d4144f79bdd9dd04a287c"},
		{40, "dfa66747de9ae63030ca32611497c827"},
		{64, "51f0bebf7e3b9d92fc49741779363cfe"},
	}
	for _, c := range cases {
		got, err := computeMAC(AlgoAES, CipherAES_CBC, key, msg[:c.n])
		if err != nil {
			t.Fatal(err)
		}
		if hex.EncodeToString(got) != c.want {
			t.Errorf("CMAC(len %d) = %x, want %s", c.n, got, c.want)
		}
	}
}

// The CryptoProvider path (HSM) must give the pySim packets too.
func TestBuildCommandPacket_WithCryptoProvider(t *testing.T) {
	n := 0
	for _, v := range loadVectors(t).CommandPackets {
		if !v.SPI.Ciphering || v.SPI.RCCCDS != "cc" {
			continue
		}
		n++
		sp := profileFromVector(t, v.SPI, v.KIc, v.KID)
		provider := &testCryptoProvider{algoKIc: sp.KIcAlgo, algoKID: sp.KIDAlgo,
			cipherKey: mustDecodeHex(t, v.KIc.Key), signingKey: mustDecodeHex(t, v.KID.Key)}
		in := &CommandPacketInput{UserData: mustDecodeHex(t, v.UserData), CryptoProvider: provider, CardID: "test-card"}
		copy(in.TAR[:], mustDecodeHex(t, v.TAR))
		copy(in.Counter[:], mustDecodeHex(t, v.Counter))
		got, err := sp.BuildCommandPacket(in)
		if err != nil {
			t.Fatalf("%s: %v", v.Name, err)
		}
		if g := hex.EncodeToString(got); g != v.Expected {
			t.Errorf("%s: provider packet differs from pySim\n  got:  %s\n  want: %s", v.Name, g, v.Expected)
		}
		if !provider.macCalled || !provider.encryptCalled {
			t.Errorf("%s: provider not used for both MAC and encryption", v.Name)
		}
	}
	if n == 0 {
		t.Fatal("no CC+ciphering vectors")
	}
}

type testCryptoProvider struct {
	algoKIc, algoKID      byte
	cipherKey, signingKey []byte
	macCalled             bool
	encryptCalled         bool
}

func (p *testCryptoProvider) ComputeMAC(_ context.Context, _ string, _, mode string, data []byte) ([]byte, error) {
	p.macCalled = true
	return computeMAC(p.algoKID, mapCipherMode(mode), p.signingKey, data)
}

func (p *testCryptoProvider) Encrypt(_ context.Context, _ string, _, mode string, data []byte) ([]byte, error) {
	p.encryptCalled = true
	return cbcEncrypt(p.algoKIc, mapCipherMode(mode), p.cipherKey, data)
}
