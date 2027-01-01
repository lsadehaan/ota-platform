package scp81

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"

	"go.uber.org/zap"

	"ota-platform/internal/derive"
	"ota-platform/internal/keystore"
	"ota-platform/pkg/scp81"
)

// labelMethod stores the example script examples/label-tlv-cmac.js as the
// active method "label-tlv-cmac", if it is not there yet.
func labelMethod(t testing.TB, e *env) *derive.Service {
	t.Helper()
	ctx := context.Background()
	s := derive.NewService(e.db, e.m.store.keys, nil, zap.NewNop())
	ms, err := s.Methods(ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range ms {
		if m.Name == "label-tlv-cmac" {
			return s
		}
	}
	src, err := os.ReadFile("../derive/examples/label-tlv-cmac.js")
	if err != nil {
		t.Fatal(err)
	}
	vec, err := os.ReadFile("../derive/examples/label-tlv-cmac.json")
	if err != nil {
		t.Fatal(err)
	}
	vs, err := derive.ParseVectors(string(vec))
	if err != nil {
		t.Fatal(err)
	}
	m, err := s.CreateMethod(ctx, "label-tlv-cmac", "", &derive.Draft{Source: string(src), Vectors: vs}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if res, ok, err := s.Activate(ctx, m.ID, 1); err != nil || !ok {
		t.Fatal(res, err)
	}
	return s
}

// addMaster stores a random AES master key and returns its value.
func addMaster(t testing.TB, s *derive.Service, label string) []byte {
	t.Helper()
	key := make([]byte, 16)
	_, _ = rand.Read(key)
	kcv, _ := keystore.KCV(keystore.KCVAES01, key)
	if _, err := s.AddMasterKey(context.Background(), derive.NewMasterKey{Label: label, Algorithm: derive.AlgAES, Provider: derive.ProviderSoftware,
		Value: append([]byte(nil), key...), KCV: kcv}, "test"); err != nil {
		t.Fatal(err)
	}
	return key
}

func labelIdentity(label, iccid string) []byte {
	number := iccid
	if len(number)%2 == 1 {
		number += "f"
	}
	id := append([]byte{0x80, byte(len(label))}, label...)
	id = append(id, 0x81, byte(len(number)/2))
	return append(id, mustHex(number)...)
}

// deriveCard makes the card's PSK a derived one, with a master key of its
// own, and returns its identity and that key.
func deriveCard(t testing.TB, e *env) (identity, master []byte) {
	t.Helper()
	s := labelMethod(t, e)
	label := "MK-" + e.cardID[:13]
	master = addMaster(t, s, label)
	identity = labelIdentity(label, e.iccid(t))
	if err := e.m.store.PutCardSettings(context.Background(), e.cardID, derivedSettingsOf(identity, label)); err != nil {
		t.Fatal(err)
	}
	return identity, master
}

func derivedSettingsOf(identity []byte, labels ...string) CardSettings {
	return CardSettings{SDAID: labISD, IdentityFormat: "opaque", OpaqueIdentity: identity, KVN: 0x40, PSKKID: 1,
		PSKSource: keystore.PSKDerived, PSKMethod: "label-tlv-cmac", PSKMasterKeys: labels}
}

func (e *env) iccid(t testing.TB) string {
	t.Helper()
	var iccid string
	if err := e.db.Raw(`SELECT iccid FROM cards WHERE id = ?`, e.cardID).Scan(&iccid).Error; err != nil {
		t.Fatal(err)
	}
	return iccid
}

// opensslPSK computes the PSK of the example with the openssl command.
func opensslPSK(t testing.TB, master []byte, iccid string, kvn, kid byte) []byte {
	t.Helper()
	number := labelIdentity("", iccid)[4:]
	info := append(append([]byte{}, number...), kvn, kid)
	out, err := exec.Command("openssl", "kdf", "-keylen", "16", "-kdfopt", "mac:CMAC", "-kdfopt", "cipher:AES-128-CBC", //nolint:gosec // test
		"-kdfopt", "mode:COUNTER", "-kdfopt", "hexkey:"+hex.EncodeToString(master), "-kdfopt", "salt:PSK",
		"-kdfopt", "hexinfo:"+hex.EncodeToString(info), "-binary", "KBKDF").Output()
	if err != nil || len(out) != 16 {
		t.Fatalf("openssl kdf: %v %x", err, out)
	}
	return out
}

func (e *env) refused(identity []byte) bool {
	return e.keyReq("PSK "+hex.EncodeToString(identity)+"\n") == "NO"
}

func TestDerivedPSK(t *testing.T) {
	e := newEnv(t, twoStepPlan(t))
	ctx := context.Background()
	id, master := deriveCard(t, e)
	e.trigger("dddddddd-dddd-dddd-dddd-dddddddddddd")
	tk, psk := e.handshake(id)
	if !bytes.Equal(psk, opensslPSK(t, master, e.iccid(t), 0x40, 1)) {
		t.Fatal("the derived PSK is not the one OpenSSL computes")
	}
	c := e.connect(tk)
	if r := c.mustPost("/scp81/admin", nil, nil); r.status != 200 {
		t.Fatalf("%d", r.status)
	}
	res, err := e.m.CheckPSK(ctx, e.cardID)
	must(t, err)
	kcv, _ := keystore.KCV(keystore.KCVSHA1, psk)
	if len(res) != 1 || !res[0].OK || res[0].KCV != hex.EncodeToString(kcv) {
		t.Fatalf("check: %+v", res)
	}
	// An identity nobody registered is unknown, also one the script would accept.
	other := append([]byte(nil), id...)
	other[len(other)-1] ^= 0x01
	if !e.refused(other) {
		t.Fatal("near-identical identity accepted")
	}
	// A card needs a method and master keys that exist.
	s := labelMethod(t, e)
	label := "MK-" + e.cardID[:13]
	for want, in := range map[string]CardSettings{
		"needs a method":       {PSKSource: keystore.PSKDerived},
		"1 to 8 master keys":   {PSKSource: keystore.PSKDerived, PSKMethod: "label-tlv-cmac"},
		"no derivation method": {PSKSource: keystore.PSKDerived, PSKMethod: "x", PSKMasterKeys: []string{label}},
		"no master key":        {PSKSource: keystore.PSKDerived, PSKMethod: "label-tlv-cmac", PSKMasterKeys: []string{`a","b`}},
		"named twice":          {PSKSource: keystore.PSKDerived, PSKMethod: "label-tlv-cmac", PSKMasterKeys: []string{label, label}},
	} {
		in.SDAID, in.IdentityFormat, in.OpaqueIdentity, in.KVN, in.PSKKID = labISD, "opaque", id, 0x40, 1
		if err := e.m.store.PutCardSettings(ctx, e.cardID, in); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: %v", want, err)
		}
	}
	// What a card uses stays.
	if err := s.DeleteMasterKey(ctx, label); err == nil {
		t.Error("master key in use deleted")
	}
}

// The label in the identity selects the master key, among those the card may use.
func TestLabelSelectsAllowedMasterKey(t *testing.T) {
	e := newEnv(t, twoStepPlan(t))
	s := labelMethod(t, e)
	a, b := "NULL", "B-"+e.cardID[:13] // NULL means something in an array literal
	keyA, keyB := addMaster(t, s, a), addMaster(t, s, b)
	iccid := e.iccid(t)
	put := func(label string, allowed ...string) []byte {
		id := labelIdentity(label, iccid)
		must(t, e.m.store.PutCardSettings(context.Background(), e.cardID, derivedSettingsOf(id, allowed...)))
		return id
	}
	for _, c := range []struct {
		label  string
		master []byte
	}{{a, keyA}, {b, keyB}} {
		if _, psk := e.handshake(put(c.label, a, b)); !bytes.Equal(psk, opensslPSK(t, c.master, iccid, 0x40, 1)) {
			t.Errorf("label %s: wrong PSK", c.label)
		}
	}
	if !e.refused(put(b, a)) {
		t.Error("the card used a master key it may not use")
	}
	if !e.refused(put("UNKNOWN", a)) {
		t.Error("PSK from an unknown label")
	}
	res, err := e.m.CheckPSK(context.Background(), e.cardID)
	must(t, err)
	if len(res) != 1 || res[0].OK || !strings.Contains(res[0].Error, `may not use master key "UNKNOWN"`) {
		t.Fatalf("check: %+v", res)
	}
	// An identity of another card, registered for this one: the script refuses it.
	id := labelIdentity(a, "89990000000000000000")
	must(t, e.m.store.PutCardSettings(context.Background(), e.cardID, derivedSettingsOf(id, a)))
	if !e.refused(id) {
		t.Error("identity with another card's number accepted")
	}
}

// The identity of a real card can be longer than the example's.
func TestDerivedPSKWithLongIdentity(t *testing.T) {
	e := newEnv(t, twoStepPlan(t))
	ctx := context.Background()
	s := labelMethod(t, e)
	label := "LONG-" + e.cardID[:13]
	addMaster(t, s, label)
	name := "long-" + e.cardID[:8]
	m, err := s.CreateMethod(ctx, name, "", &derive.Draft{
		Source: fmt.Sprintf(`function derive(input) { return crypto.aesCmac(keys.master(%q), input.identity) }`, label),
		Vectors: []derive.Vector{{Name: "RFC 4493, example 2", Identity: "6bc1bee22e409f96e93d7e117393172a", KVN: 64, KID: 1,
			Keys: map[string]derive.TestKey{label: {Algorithm: "aes", Value: "2b7e151628aed2a6abf7158809cf4f3c"}},
			PSK:  "070a16b46b4d4144f79bdd9dd04a287c"}},
	}, "test")
	must(t, err)
	if res, ok, err := s.Activate(ctx, m.ID, 1); err != nil || !ok {
		t.Fatal(res, err)
	}
	for _, n := range []int{74, 128, 255} {
		id := syntheticIdentity(e, n)
		in := derivedSettingsOf(id, label)
		in.PSKMethod = name
		must(t, e.m.store.PutCardSettings(ctx, e.cardID, in))
		if _, psk := e.handshake(id); len(psk) != 16 {
			t.Errorf("%d bytes: %d-byte PSK", n, len(psk))
		}
	}
}

// What the PSK of one handshake costs, stored against derived, with the
// database lookups.
func BenchmarkResolvePSK(b *testing.B) {
	e := newEnv(b, twoStepPlan(b))
	// The connections an engine has; with the default of two idle ones the
	// parallel runs would measure new connections.
	pool, err := e.db.DB()
	must(b, err)
	pool.SetMaxOpenConns(25)
	pool.SetMaxIdleConns(25)
	run := func(name string, identity []byte) {
		lookup, _ := scp81.LookupKey(identity)
		resolve := func() {
			m, err := e.m.psk.ResolvePSK(context.Background(), lookup, identity)
			if err != nil || len(m.PSK) != 16 {
				b.Error(len(m.PSK), err)
			}
		}
		b.Run(name, func(b *testing.B) {
			for b.Loop() {
				resolve()
			}
		})
		b.Run(name+"/parallel", func(b *testing.B) {
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					resolve()
				}
			})
		})
	}
	run("stored", e.identity(0x40))
	id, _ := deriveCard(b, e)
	run("script", id)
}
