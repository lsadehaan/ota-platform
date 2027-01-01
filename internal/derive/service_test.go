package derive

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"ota-platform/internal/keystore"
	"ota-platform/internal/testdb"
)

func TestMain(m *testing.M) { os.Exit(testdb.Main(m)) }

func testStore(t *testing.T, db *gorm.DB) *keystore.Store {
	t.Helper()
	k := make([]byte, 32)
	_, _ = rand.Read(k)
	w, err := keystore.NewSoftwareWrapper(k)
	if err != nil {
		t.Fatal(err)
	}
	return keystore.NewStore(db, w, keystore.TransportKeys{"tk": []byte("0123456789abcdef")})
}

func example(t *testing.T, name string) *Draft {
	t.Helper()
	src, err := os.ReadFile("examples/" + name + ".js")
	if err != nil {
		t.Fatal(err)
	}
	vec, err := os.ReadFile("examples/" + name + ".json")
	if err != nil {
		t.Fatal(err)
	}
	vs, err := ParseVectors(string(vec))
	if err != nil {
		t.Fatal(err)
	}
	return &Draft{Source: string(src), Vectors: vs}
}

func problem(t *testing.T, err error, kind ProblemKind, want string) {
	t.Helper()
	var p *Problem
	if !errors.As(err, &p) || p.Kind != kind || !strings.Contains(p.Msg, want) {
		t.Errorf("%v, want kind %d %q", err, kind, want)
	}
}

// Two engines on one database: a change through one counts at the other with
// the next card, and nothing is lost when one is gone.
func TestEnginesShareMethodsAndKeys(t *testing.T) {
	db := testdb.DB(t)
	ctx := context.Background()
	ks := testStore(t, db)
	a, b := NewService(db, ks, nil, zap.NewNop()), NewService(db, ks, nil, zap.NewNop())

	value := make([]byte, 16)
	_, _ = rand.Read(value)
	kcv, _ := keystore.KCV(keystore.KCVAESZero, value)
	if _, err := a.AddMasterKey(ctx, NewMasterKey{Label: "SHARED-1", Algorithm: AlgAES, Provider: ProviderSoftware, Value: bytes.Clone(value), KCV: kcv}, "t"); err != nil {
		t.Fatal(err)
	}
	draft := func(data, psk string) *Draft {
		return &Draft{Source: `function derive(input) { return crypto.aesCmac(keys.master("SHARED-1"), ` + data + `) }`,
			Vectors: []Vector{{Name: "v", Identity: "6bc1bee22e409f96e93d7e117393172a", KVN: 1, KID: 1, PSK: psk,
				Keys: map[string]TestKey{"SHARED-1": {AlgAES, "2b7e151628aed2a6abf7158809cf4f3c"}}}}}
	}
	// RFC 4493, examples 2 and 1.
	m, err := a.CreateMethod(ctx, "shared", "", draft("input.identity", "070a16b46b4d4144f79bdd9dd04a287c"), "t")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.AddVersion(ctx, m.ID, draft("bytes.of()", "bb1d6929e95937287fa37d129b756746"), "t"); err != nil {
		t.Fatal(err)
	}
	soft := &SoftKey{key: value}
	// The version comes with the lookup of the card (keystore.ResolvePSK).
	get := func(s *Service) ([]byte, error) {
		m, err := s.Method(ctx, m.ID)
		if err != nil || m.ActiveVersion == nil {
			t.Fatal(m, err)
		}
		return s.DerivePSK(ctx, keystore.DeriveRequest{MethodID: m.ID, Version: *m.ActiveVersion, MasterKeys: []string{"SHARED-1"}, Identity: []byte("card")})
	}
	for version, data := range map[int][]byte{1: []byte("card"), 2: nil} {
		if res, ok, err := a.Activate(ctx, m.ID, version); err != nil || !ok {
			t.Fatal(res, err)
		}
		want, _ := soft.CMAC(ctx, data)
		for _, s := range []*Service{a, b} {
			if got, err := get(s); err != nil || !bytes.Equal(got, want) {
				t.Errorf("version %d: %x %v, want %x", version, got, err, want)
			}
		}
	}
	// Many cards at once at an engine that has just started.
	c := NewService(db, ks, nil, zap.NewNop())
	var wg sync.WaitGroup
	for range 32 {
		wg.Go(func() {
			if _, err := get(c); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	// A master key removed through one engine is gone at the other.
	if err := b.DeleteMasterKey(ctx, "SHARED-1"); err != nil {
		t.Fatal(err)
	}
	if _, err := get(a); err == nil || !strings.Contains(err.Error(), "no master key") {
		t.Errorf("deleted master key: %v", err)
	}
}

func TestMethodVersions(t *testing.T) {
	db := testdb.DB(t)
	ctx := context.Background()
	s := NewService(db, testStore(t, db), nil, zap.NewNop())
	good := example(t, "text-des3")
	m, err := s.CreateMethod(ctx, "versions", "example", good, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if m.ActiveVersion != nil || m.LatestVersion != 1 {
		t.Fatalf("%+v", m)
	}
	_, err = s.CreateMethod(ctx, "versions", "", good, "admin")
	problem(t, err, Conflict, "already exists")
	_, err = s.CreateMethod(ctx, "Bad Name", "", good, "admin")
	problem(t, err, Invalid, "method name")

	// A version whose vectors fail is kept and cannot be made active.
	wrong := example(t, "text-des3")
	wrong.Source = strings.Replace(wrong.Source, `"ffffffffffffffff"`, `"fffffffffffffffe"`, 1)
	v, err := s.AddVersion(ctx, m.ID, wrong, "admin")
	if err != nil || v.Version != 2 || v.Active {
		t.Fatal(v, err)
	}
	if res, ok, err := s.Activate(ctx, m.ID, 1); err != nil || !ok {
		t.Fatal(res, err)
	}
	res, ok, err := s.Activate(ctx, m.ID, 2)
	if err != nil || ok || res[0].OK {
		t.Fatalf("%+v %v %v", res, ok, err)
	}
	if got, _ := s.Method(ctx, m.ID); got.ActiveVersion == nil || *got.ActiveVersion != 1 {
		t.Fatalf("%+v", got)
	}
	// Not even by hand: each engine runs the vectors before first use.
	if err := db.Exec(`UPDATE derivation_methods SET active_version = 2 WHERE id = ?`, m.ID).Error; err != nil {
		t.Fatal(err)
	}
	_, err = s.DerivePSK(ctx, keystore.DeriveRequest{MethodID: m.ID, Version: 2, Identity: []byte("x")})
	if err == nil || !strings.Contains(err.Error(), "fails test vector") {
		t.Errorf("failing version used: %v", err)
	}
	// Versions are fixed in the database.
	if err := db.Exec(`UPDATE derivation_method_versions SET created_by = 'x' WHERE method_id = ?`, m.ID).Error; err == nil {
		t.Error("a version was changed")
	}
	if err := db.Exec(`INSERT INTO derivation_method_versions (method_id, version, source, source_sha256, vectors) VALUES (?, 3, 'x', sha256('y'), '[]')`, m.ID).Error; err == nil {
		t.Error("a version with a wrong hash was stored")
	}

	for want, d := range map[string]*Draft{
		"does not compile":   {Source: "class A {}", Vectors: good.Vectors},
		"1 to 32 test":       {Source: good.Source},
		"must have a psk":    {Source: good.Source, Vectors: good.Vectors[2:]},
		"give psk":           {Source: good.Source, Vectors: []Vector{{Identity: "00", KVN: 1, KID: 1, Keys: good.Vectors[0].Keys}}},
		"kvn and kid":        {Source: good.Source, Vectors: []Vector{{Identity: "00", Keys: good.Vectors[0].Keys}}},
		"keys must hold":     {Source: good.Source, Vectors: []Vector{{Identity: "00", KVN: 1, KID: 1}}},
		"16 or 24 bytes":     {Source: good.Source, Vectors: []Vector{{Identity: "00", KVN: 1, KID: 1, Keys: map[string]TestKey{"a": {AlgDES, "00"}}}}},
		"master key label":   {Source: good.Source, Vectors: []Vector{{Identity: "00", KVN: 1, KID: 1, Keys: map[string]TestKey{"a b": {AlgAES, "00"}}}}},
		"psk must be 16":     {Source: good.Source, Vectors: []Vector{{Identity: "00", KVN: 1, KID: 1, Keys: good.Vectors[0].Keys, PSK: "00"}}},
		"identity must be 1": {Source: good.Source, Vectors: []Vector{{KVN: 1, KID: 1, Keys: good.Vectors[0].Keys}}},
	} {
		_, err := s.AddVersion(ctx, m.ID, d, "admin")
		problem(t, err, Invalid, want)
	}
	_, err = s.AddVersion(ctx, uuid.New(), good, "admin")
	problem(t, err, NotFound, "No derivation method")
	_, _, err = s.Activate(ctx, m.ID, 9)
	problem(t, err, NotFound, "No such version")
	if _, err := s.DeleteMethod(ctx, m.ID); err != nil {
		t.Fatal(err)
	}
	_, err = s.Versions(ctx, m.ID)
	problem(t, err, NotFound, "No derivation method")
}

func TestMasterKeys(t *testing.T) {
	db := testdb.DB(t)
	ctx := context.Background()
	ks := testStore(t, db)
	s := NewService(db, ks, nil, zap.NewNop())
	value := make([]byte, 32)
	_, _ = rand.Read(value)
	soft := &SoftKey{alg: AlgHMAC, key: value}
	kcv, _ := KCV(ctx, soft, KCVHMACSHA256)
	n := func(f func(*NewMasterKey)) NewMasterKey {
		k := NewMasterKey{Label: "MK-HMAC", Algorithm: AlgHMAC, Provider: ProviderSoftware, Value: bytes.Clone(value), KCV: kcv}
		f(&k)
		return k
	}
	for want, k := range map[string]NewMasterKey{
		"master key label": n(func(k *NewMasterKey) { k.Label = "a/b" }),
		"algorithm must":   n(func(k *NewMasterKey) { k.Algorithm = "rsa" }),
		"kcv is required":  n(func(k *NewMasterKey) { k.KCV = nil }),
		"not that of":      n(func(k *NewMasterKey) { k.KCV = []byte{1, 2, 3} }),
		"does not apply":   n(func(k *NewMasterKey) { k.KCVMethod = KCVAES01 }),
		"one of the two":   n(func(k *NewMasterKey) { k.Value = nil }),
		"16 to 64 bytes":   n(func(k *NewMasterKey) { k.Value = []byte{1} }),
		"must be software": n(func(k *NewMasterKey) { k.Provider = "pkcs11" }),
		"unknown transport": n(func(k *NewMasterKey) {
			k.Value, k.Wrapped = nil, &keystore.TransportWrapped{TransportKeyRef: "x", Alg: "aes-ecb", Ciphertext: value}
		}),
		"16, 24 or 32 bytes": n(func(k *NewMasterKey) { k.Algorithm, k.Value = AlgAES, []byte{1} }),
	} {
		_, err := s.AddMasterKey(ctx, k, "admin")
		problem(t, err, Invalid, want)
	}
	info, err := s.AddMasterKey(ctx, n(func(*NewMasterKey) {}), "admin")
	if err != nil || info.Label != "MK-HMAC" || *info.Length != 32 || info.KCVMethod != KCVHMACSHA256 {
		t.Fatalf("%+v %v", info, err)
	}
	_, err = s.AddMasterKey(ctx, n(func(*NewMasterKey) {}), "admin")
	problem(t, err, Conflict, "already")

	// At rest it is wrapped, and bound to its label.
	var wrapped []byte
	if err := db.Raw(`SELECT wrapped_key FROM master_keys WHERE label = 'MK-HMAC'`).Row().Scan(&wrapped); err != nil || bytes.Contains(wrapped, value) || len(wrapped) != 12+32+16 {
		t.Fatal(len(wrapped), err)
	}
	if err := db.Exec(`UPDATE master_keys SET label = 'MK-OTHER' WHERE label = 'MK-HMAC'`).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := s.openMasterKey(ctx, "MK-OTHER"); !errors.Is(err, keystore.ErrUnwrap) {
		t.Errorf("relabelled key opened: %v", err)
	}
	if err := db.Exec(`UPDATE master_keys SET label = 'MK-HMAC' WHERE label = 'MK-OTHER'`).Error; err != nil {
		t.Fatal(err)
	}

	// A master key is not a test key, and the other way round.
	d := &Draft{Source: `function derive(i) { return crypto.hmac("sha256", keys.master("T"), i.identity) }`,
		Vectors: []Vector{{Identity: "00", KVN: 1, KID: 1, Error: "x", Keys: map[string]TestKey{"T": {AlgHMAC, hexOf(value)}}}}}
	_, err = s.DryRun(ctx, d)
	problem(t, err, Invalid, "made-up keys")
	d.Vectors[0].Keys["T"] = TestKey{AlgAES, hexOf(value)} // the same bytes for another algorithm
	_, err = s.DryRun(ctx, d)
	problem(t, err, Invalid, "made-up keys")
	d.Vectors[0].Error, d.Vectors[0].PSK = "", strings.Repeat("00", 32)
	_, err = s.CreateMethod(ctx, "real-key", "", d, "admin")
	problem(t, err, Invalid, "made-up keys")
	if err := s.DeleteMasterKey(ctx, "MK-HMAC"); err != nil {
		t.Fatal(err)
	}
	m, err := s.CreateMethod(ctx, "real-key", "", d, "admin") // as an AES key
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.AddMasterKey(ctx, n(func(*NewMasterKey) {}), "admin")
	problem(t, err, Invalid, "stored in clear")
	if _, err := s.DeleteMethod(ctx, m.ID); err != nil {
		t.Fatal(err)
	}

	// A dry run gives the key of a test key.
	d.Vectors[0].Keys["T"] = TestKey{AlgHMAC, hexOf(value)}
	res, err := s.DryRun(ctx, &Draft{Source: d.Source, Vectors: []Vector{{Identity: "00", KVN: 1, KID: 1, Keys: d.Vectors[0].Keys}}})
	if err != nil || len(res) != 1 || !res[0].OK || len(res[0].PSK) != 64 {
		t.Fatalf("%+v %v", res, err)
	}
	// Encrypted under a transport key.
	tk := &SoftKey{alg: AlgAES, key: []byte("0123456789abcdef")}
	ct, _ := tk.Encrypt(ctx, ECB, nil, value)
	if _, err := s.AddMasterKey(ctx, n(func(k *NewMasterKey) {
		k.Value, k.Wrapped = nil, &keystore.TransportWrapped{TransportKeyRef: "tk", Alg: "aes-ecb", Ciphertext: ct}
	}), "admin"); err != nil {
		t.Fatal(err)
	}
	if err := s.DeleteMasterKey(ctx, "MK-HMAC"); err != nil {
		t.Fatal(err)
	}
	problem(t, s.DeleteMasterKey(ctx, "MK-HMAC"), NotFound, "No master key")
}

func hexOf(b []byte) string {
	const d = "0123456789abcdef"
	var sb strings.Builder
	for _, x := range b {
		sb.WriteByte(d[x>>4])
		sb.WriteByte(d[x&15])
	}
	return sb.String()
}
