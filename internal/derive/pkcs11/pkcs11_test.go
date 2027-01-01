//go:build pkcs11

package pkcs11

// Tests against SoftHSM2 (Debian: softhsm2). Needs its library, by default
// /usr/lib/softhsm/libsofthsm2.so, or SOFTHSM2_MODULE.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	p11 "github.com/miekg/pkcs11"
	"go.uber.org/zap"

	"ota-platform/internal/derive"
	"ota-platform/internal/keystore"
	"ota-platform/internal/testdb"
)

var module = "/usr/lib/softhsm/libsofthsm2.so"

func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "softhsm")
	if err != nil {
		panic(err)
	}
	if v := os.Getenv("SOFTHSM2_MODULE"); v != "" {
		module = v
	}
	conf := filepath.Join(dir, "softhsm2.conf")
	if err := os.WriteFile(conf, []byte("directories.tokendir = "+dir+"\nobjectstore.backend = file\nlog.level = ERROR\n"), 0o600); err != nil {
		panic(err)
	}
	_ = os.Setenv("SOFTHSM2_CONF", conf)
	code := testdb.Main(m)
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

const testPIN = "482915"

var tokens int

// newToken makes an empty token with the name of the test and connects to it.
func newToken(t testing.TB) *Provider {
	t.Helper()
	tokens++ // a benchmark runs several times
	name := fmt.Sprintf("%.24s-%d", t.Name(), tokens)
	lib := p11.New(module)
	if lib == nil {
		t.Fatalf("cannot load %s", module)
	}
	check(t, lib.Initialize())
	slots, err := lib.GetSlotList(true)
	check(t, err)
	// SoftHSM2 always shows one token that is not initialised: the last.
	check(t, lib.InitToken(slots[len(slots)-1], "99999999", name))
	slots, err = lib.GetSlotList(true)
	check(t, err)
	done := false
	for _, s := range slots {
		info, err := lib.GetTokenInfo(s)
		check(t, err)
		if strings.TrimRight(info.Label, " ") != name {
			continue
		}
		sh, err := lib.OpenSession(s, p11.CKF_SERIAL_SESSION|p11.CKF_RW_SESSION)
		check(t, err)
		check(t, lib.Login(sh, p11.CKU_SO, "99999999"))
		check(t, lib.InitPIN(sh, testPIN))
		check(t, lib.CloseSession(sh))
		done = true
	}
	check(t, lib.Finalize())
	lib.Destroy()
	if !done {
		t.Fatal("no token")
	}
	pin := filepath.Join(t.TempDir(), "pin")
	check(t, os.WriteFile(pin, []byte(testPIN+"\n"), 0o600))
	for k, v := range map[string]string{derive.EnvHSM: Name, "OTA_PKCS11_MODULE": module, "OTA_PKCS11_TOKEN": name, "OTA_PKCS11_PIN_FILE": pin, "OTA_PKCS11_SESSIONS": "4"} {
		t.Setenv(k, v)
	}
	p, err := derive.ProviderFromEnv(zap.NewNop())
	check(t, err)
	t.Cleanup(func() { _ = p.Close() })
	return p.(*Provider)
}

func check(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

// put stores a key in the token, as the HSM's own tools would.
func put(t testing.TB, p *Provider, label string, keyType uint, value []byte, extractable bool) {
	t.Helper()
	sh, err := p.lib.OpenSession(p.slot, p11.CKF_SERIAL_SESSION|p11.CKF_RW_SESSION)
	check(t, err)
	defer func() { _ = p.lib.CloseSession(sh) }()
	_, err = p.lib.CreateObject(sh, []*p11.Attribute{
		p11.NewAttribute(p11.CKA_CLASS, p11.CKO_SECRET_KEY), p11.NewAttribute(p11.CKA_KEY_TYPE, keyType), p11.NewAttribute(p11.CKA_LABEL, label),
		p11.NewAttribute(p11.CKA_TOKEN, true), p11.NewAttribute(p11.CKA_PRIVATE, true), p11.NewAttribute(p11.CKA_SENSITIVE, true),
		p11.NewAttribute(p11.CKA_EXTRACTABLE, extractable), p11.NewAttribute(p11.CKA_ENCRYPT, true), p11.NewAttribute(p11.CKA_SIGN, true),
		p11.NewAttribute(p11.CKA_VALUE, value)})
	check(t, err)
}

func destroy(t testing.TB, p *Provider, label string) {
	t.Helper()
	sh, err := p.lib.OpenSession(p.slot, p11.CKF_SERIAL_SESSION|p11.CKF_RW_SESSION)
	check(t, err)
	defer func() { _ = p.lib.CloseSession(sh) }()
	check(t, p.lib.FindObjectsInit(sh, []*p11.Attribute{p11.NewAttribute(p11.CKA_LABEL, label)}))
	objs, _, err := p.lib.FindObjects(sh, 2)
	check(t, err)
	check(t, p.lib.FindObjectsFinal(sh))
	if len(objs) != 1 {
		t.Fatalf("%d keys named %q", len(objs), label)
	}
	check(t, p.lib.DestroyObject(sh, objs[0]))
}

func randomKey(n int) []byte {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return b
}

// Each operation gives in the HSM what the software gives.
func TestOperations(t *testing.T) {
	p := newToken(t)
	ctx := context.Background()
	iv16, iv8, data := randomKey(16), randomKey(8), randomKey(48)
	for _, c := range []struct {
		label, alg string
		keyType    uint
		size       int
	}{
		{"aes-16", derive.AlgAES, p11.CKK_AES, 16}, {"aes-24", derive.AlgAES, p11.CKK_AES, 24}, {"aes-32", derive.AlgAES, p11.CKK_AES, 32},
		{"des-16", derive.AlgDES, p11.CKK_DES2, 16}, {"des-24", derive.AlgDES, p11.CKK_DES3, 24},
		{"hmac-48", derive.AlgHMAC, p11.CKK_GENERIC_SECRET, 48}, {"hmac-64", derive.AlgHMAC, p11.CKK_GENERIC_SECRET, 64},
	} {
		value := randomKey(c.size)
		put(t, p, c.label, c.keyType, value, false)
		soft, err := derive.NewSoftKey(c.alg, value)
		check(t, err)
		k, err := p.Open(ctx, derive.KeyRef{Label: c.label, Algorithm: c.alg, ID: c.label, Check: noCheck})
		if err != nil {
			t.Errorf("%s: %v", c.label, err)
			continue
		}
		same := func(name string, f func(derive.MasterKey) ([]byte, error)) {
			t.Helper()
			want, err := f(soft)
			check(t, err)
			if got, err := f(k); err != nil || !bytes.Equal(got, want) {
				t.Errorf("%s %s: %x %v, want %x", c.label, name, got, err, want)
			}
		}
		switch c.alg {
		case derive.AlgHMAC:
			for _, h := range []string{derive.SHA256, derive.SHA384} {
				same(h, func(k derive.MasterKey) ([]byte, error) { return k.HMAC(ctx, h, data) })
			}
			if _, err := k.HKDFExtract(ctx, derive.SHA256, nil); !errors.Is(err, derive.ErrNotSupported) {
				t.Errorf("HKDF extract: %v", err)
			}
		default:
			iv := iv16
			if c.alg == derive.AlgDES {
				iv = iv8
			} else {
				same("CMAC", func(k derive.MasterKey) ([]byte, error) { return k.CMAC(ctx, data[:37]) })
				same("CMAC of nothing", func(k derive.MasterKey) ([]byte, error) { return k.CMAC(ctx, nil) })
			}
			same("ECB", func(k derive.MasterKey) ([]byte, error) { return k.Encrypt(ctx, derive.ECB, nil, data) })
			same("CBC", func(k derive.MasterKey) ([]byte, error) { return k.Encrypt(ctx, derive.CBC, iv, data) })
		}
		for _, m := range derive.KCVMethods(c.alg) {
			same(m, func(k derive.MasterKey) ([]byte, error) { return derive.KCV(ctx, k, m) })
		}
	}
	// What is not a key for the purpose is refused.
	put(t, p, "short", p11.CKK_GENERIC_SECRET, randomKey(12), false)
	put(t, p, "readable", p11.CKK_AES, randomKey(16), true)
	put(t, p, "twice", p11.CKK_AES, randomKey(16), false)
	put(t, p, "twice", p11.CKK_AES, randomKey(16), false)
	for want, c := range map[string][2]string{
		"no secret key named":      {"missing", derive.AlgAES},
		"several secret keys":      {"twice", derive.AlgAES},
		"has 12 bytes":             {"short", derive.AlgHMAC},
		"can be read out":          {"readable", derive.AlgAES},
		"is not for algorithm des": {"aes-16", derive.AlgDES},
	} {
		k, err := p.Open(ctx, derive.KeyRef{Label: c[0], Algorithm: c[1]})
		check(t, err)
		if c[1] == derive.AlgHMAC {
			_, err = k.HMAC(ctx, derive.SHA256, nil)
		} else {
			_, err = k.Encrypt(ctx, derive.ECB, nil, make([]byte, 16))
		}
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v, want %q", err, want)
		}
	}
}

// The example scripts give the PSKs of their test vectors with the keys in
// the HSM.
func TestExamples(t *testing.T) {
	p := newToken(t)
	ctx := context.Background()
	types := map[string]uint{derive.AlgAES: p11.CKK_AES, derive.AlgDES: p11.CKK_DES2}
	stored := map[string]bool{}
	for _, name := range []string{"label-tlv-cmac", "text-des3"} {
		src, err := os.ReadFile("../examples/" + name + ".js")
		check(t, err)
		vec, err := os.ReadFile("../examples/" + name + ".json")
		check(t, err)
		vs, err := derive.ParseVectors(string(vec))
		check(t, err)
		prog, err := derive.Compile(string(src))
		check(t, err)
		n := 0
		for _, v := range vs {
			if v.PSK == "" {
				continue
			}
			for _, k := range v.Keys {
				value, err := hex.DecodeString(k.Value)
				check(t, err)
				typ := types[k.Algorithm]
				if k.Algorithm == derive.AlgDES && len(value) == 24 {
					typ = p11.CKK_DES3
				}
				if id := k.Algorithm + k.Value; !stored[id] {
					put(t, p, id, typ, value, false)
					stored[id] = true
				}
			}
			id, err := hex.DecodeString(v.Identity)
			check(t, err)
			psk, err := prog.Run(ctx, derive.Input{Purpose: derive.PurposeSCP81PSK, Identity: id, ICCID: v.ICCID, IMSI: v.IMSI, EID: v.EID, KVN: byte(v.KVN), KID: byte(v.KID)},
				func(ctx context.Context, label string) (derive.MasterKey, error) {
					return p.Open(ctx, derive.KeyRef{Label: v.Keys[label].Algorithm + v.Keys[label].Value, Algorithm: v.Keys[label].Algorithm})
				})
			if err != nil || hex.EncodeToString(psk) != v.PSK {
				t.Errorf("%s, %s: %x %v, want %s", name, v.Name, psk, err, v.PSK)
			}
			n++
		}
		if n == 0 {
			t.Errorf("%s: no vector ran", name)
		}
	}
}

// A card's PSK with the master key in the HSM, from the API's service to the
// PSK, through a lost connection and a key replaced under its name.
func TestService(t *testing.T) {
	db := testdb.DB(t)
	p := newToken(t)
	ctx := context.Background()
	w, err := keystore.NewSoftwareWrapper(randomKey(32))
	check(t, err)
	s := derive.NewService(db, keystore.NewStore(db, w, nil), p, zap.NewNop())
	value := randomKey(16)
	put(t, p, "operator key 1", p11.CKK_AES, value, false)
	kcv, err := keystore.KCV(keystore.KCVAESZero, value)
	check(t, err)
	n := derive.NewMasterKey{Label: "HSM-1", Algorithm: derive.AlgAES, Provider: Name, HSMLabel: "operator key 1", KCV: []byte{1, 2, 3}}
	if _, err := s.AddMasterKey(ctx, n, "t"); err == nil || !strings.Contains(err.Error(), "not that of the key") {
		t.Fatalf("wrong check value: %v", err)
	}
	n.HSMLabel = "missing"
	if _, err := s.AddMasterKey(ctx, n, "t"); err == nil || !strings.Contains(err.Error(), "The HSM: ") {
		t.Fatalf("no such key: %v", err)
	}
	n.HSMLabel, n.KCV = "operator key 1", kcv
	if info, err := s.AddMasterKey(ctx, n, "t"); err != nil || info.Provider != Name {
		t.Fatal(info, err)
	}
	m, err := s.CreateMethod(ctx, "hsm", "", &derive.Draft{
		Source: `function derive(input) { return crypto.aesCmac(keys.master("HSM-1"), input.identity) }`,
		Vectors: []derive.Vector{{Identity: "6bc1bee22e409f96e93d7e117393172a", KVN: 1, KID: 1, PSK: "070a16b46b4d4144f79bdd9dd04a287c",
			Keys: map[string]derive.TestKey{"HSM-1": {Algorithm: derive.AlgAES, Value: "2b7e151628aed2a6abf7158809cf4f3c"}}}}}, "t")
	check(t, err)
	if res, ok, err := s.Activate(ctx, m.ID, 1); err != nil || !ok {
		t.Fatal(res, err)
	}
	soft, err := derive.NewSoftKey(derive.AlgAES, bytes.Clone(value))
	check(t, err)
	want, err := soft.CMAC(ctx, []byte("card"))
	check(t, err)
	get := func() ([]byte, error) {
		return s.DerivePSK(ctx, keystore.DeriveRequest{MethodID: m.ID, Version: 1, MasterKeys: []string{"HSM-1"}, Identity: []byte("card")})
	}
	many := func(when string) {
		t.Helper()
		var wg sync.WaitGroup
		for range 32 {
			wg.Go(func() {
				if got, err := get(); err != nil || !bytes.Equal(got, want) {
					t.Errorf("%s: %x %v", when, got, err)
				}
			})
		}
		wg.Wait()
	}
	many("first")
	check(t, p.lib.CloseAllSessions(p.slot))
	many("after the sessions are gone")
	// An engine without the HSM says so.
	other := derive.NewService(db, keystore.NewStore(db, w, nil), nil, zap.NewNop())
	if _, err := other.DerivePSK(ctx, keystore.DeriveRequest{MethodID: m.ID, Version: 1, MasterKeys: []string{"HSM-1"}, Identity: []byte("card")}); err == nil || !strings.Contains(err.Error(), "not connected") {
		t.Errorf("engine without HSM: %v", err)
	}
	// The same key made again is found again, with handles of the old one in
	// all sessions.
	destroy(t, p, "operator key 1")
	put(t, p, "operator key 1", p11.CKK_AES, value, false)
	many("after the key was made again")
	// Another key under the same name is noticed.
	destroy(t, p, "operator key 1")
	put(t, p, "operator key 1", p11.CKK_AES, randomKey(16), false)
	for range 8 {
		if _, err := get(); err == nil || !strings.Contains(err.Error(), "check value differs") {
			t.Errorf("replaced key used: %v", err)
		}
	}
}

// A refused PIN is tried once: a token locks after a few.
func TestWrongPIN(t *testing.T) {
	p := newToken(t)
	sh, err := p.lib.OpenSession(p.slot, p11.CKF_SERIAL_SESSION)
	check(t, err)
	check(t, p.lib.Logout(sh))
	good := p.pin
	p.pin, p.up = "000000", false
	first := p.ready(context.Background())
	p.pin = good
	second := p.ready(context.Background())
	if first == nil || second == nil || second.Error() != first.Error() {
		t.Fatalf("%v, then %v", first, second)
	}
}

func noCheck(context.Context, derive.MasterKey) error { return nil }

// Connecting again waits for the sessions in use, each session checks the key
// for itself, and a closed provider does nothing.
func TestConnectionChanges(t *testing.T) {
	p := newToken(t)
	ctx := context.Background()
	put(t, p, "k", p11.CKK_AES, randomKey(16), false)
	var checks atomic.Int32
	k, err := p.Open(ctx, derive.KeyRef{Label: "k", Algorithm: derive.AlgAES, ID: "1", Check: func(context.Context, derive.MasterKey) error {
		checks.Add(1)
		return nil
	}})
	check(t, err)
	use := func() {
		t.Helper()
		if _, err := k.CMAC(ctx, nil); err != nil {
			t.Error(err)
		}
	}
	use()
	use()
	if n := checks.Load(); n != 1 {
		t.Errorf("%d checks in one session", n)
	}
	check(t, p.with(ctx, func(*session) error { use(); return nil })) // needs a second session
	if n := checks.Load(); n != 2 {
		t.Errorf("%d checks in two sessions", n)
	}
	var busy atomic.Bool
	started := make(chan struct{})
	go func() {
		_ = p.with(ctx, func(*session) error {
			busy.Store(true)
			p.mu.Lock()
			p.up = false
			p.mu.Unlock()
			close(started)
			short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
			defer cancel()
			if _, err := k.CMAC(short, nil); !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("connected again with a session in use: %v", err)
			}
			busy.Store(false)
			return nil
		})
	}()
	<-started
	use()
	if busy.Load() {
		t.Error("connected again with a session in use")
	}
	if n := checks.Load(); n != 3 {
		t.Errorf("%d checks after the second connection", n)
	}
	// Close waits for a call under way.
	var ended atomic.Bool
	in := make(chan struct{})
	go func() {
		_ = p.with(ctx, func(*session) error {
			close(in)
			time.Sleep(200 * time.Millisecond)
			ended.Store(true)
			return nil
		})
	}()
	<-in
	check(t, p.Close())
	if !ended.Load() {
		t.Error("closed during a call")
	}
	select {
	case p.dial <- struct{}{}: // a connection attempt that hangs
	default:
		t.Error("somebody is connecting")
	}
	if err := p.ready(ctx); !errors.Is(err, errClosed) {
		t.Errorf("waiting after Close: %v", err)
	}
	if _, err := k.CMAC(ctx, nil); err == nil {
		t.Error("open after Close")
	}
}

func BenchmarkCMAC(b *testing.B) {
	p := newToken(b)
	put(b, p, "k", p11.CKK_AES, randomKey(16), false)
	prog, err := derive.Compile(`function derive(input) { return crypto.aesCmac(keys.master("k"), input.identity) }`)
	check(b, err)
	in := derive.Input{Identity: []byte("card")}
	b.RunParallel(func(pb *testing.PB) {
		for pb.Next() {
			if _, err := prog.Run(context.Background(), in, func(ctx context.Context, l string) (derive.MasterKey, error) {
				return p.Open(ctx, derive.KeyRef{Label: l, Algorithm: derive.AlgAES, ID: l, Check: noCheck})
			}); err != nil {
				b.Fatal(err)
			}
		}
	})
}
