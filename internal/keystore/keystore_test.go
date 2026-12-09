package keystore_test

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/des"
	"crypto/rand"
	"crypto/sha1" //nolint:gosec // KCV test
	"encoding/hex"
	"errors"
	"fmt"
	mrand "math/rand/v2"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"ota-platform/internal/keystore"
	"ota-platform/internal/testdb"
)

func TestMain(m *testing.M) { os.Exit(testdb.Main(m)) }

func hx(t testing.TB, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func newWrapper(t testing.TB) *keystore.SoftwareWrapper {
	t.Helper()
	k := make([]byte, 32)
	if _, err := rand.Read(k); err != nil {
		t.Fatal(err)
	}
	w, err := keystore.NewSoftwareWrapper(k)
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func TestSoftwareWrapper(t *testing.T) {
	w := newWrapper(t)
	pt := hx(t, "000102030405060708090a0b0c0d0e0f")
	ct, err := w.Wrap(pt, []byte("row-a"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(ct, pt) || len(ct) != 12+16+16 {
		t.Fatalf("wrapped form % X", ct)
	}
	got, err := w.Unwrap(w.KeyID(), ct, []byte("row-a"))
	if err != nil || !bytes.Equal(got, pt) {
		t.Fatalf("unwrap: %v", err)
	}
	if _, err := w.Unwrap(w.KeyID(), ct, []byte("row-b")); !errors.Is(err, keystore.ErrUnwrap) {
		t.Fatalf("other AAD: %v", err)
	}
	ct[20] ^= 1
	if _, err := w.Unwrap(w.KeyID(), ct, []byte("row-a")); !errors.Is(err, keystore.ErrUnwrap) {
		t.Fatalf("tampered: %v", err)
	}
	if _, err := newWrapper(t).Unwrap(w.KeyID(), ct, nil); !errors.Is(err, keystore.ErrWrongMasterKey) {
		t.Fatalf("other master key: %v", err)
	}
	if _, err := keystore.NewSoftwareWrapper(make([]byte, 16)); err == nil {
		t.Fatal("AES-128 master key accepted")
	}
}

// The check values are recomputed here with the standard library
// primitives, independently of keystore.KCV.
func TestKCV(t *testing.T) {
	aesKey := hx(t, "000102030405060708090a0b0c0d0e0f")
	b, _ := aes.NewCipher(aesKey)
	enc := func(in []byte) []byte { out := make([]byte, 16); b.Encrypt(out, in); return out[:3] }
	desKey := hx(t, "0123456789abcdeffedcba9876543210")
	d, _ := des.NewTripleDESCipher(append(append([]byte(nil), desKey...), desKey[:8]...))
	dz := make([]byte, 8)
	d.Encrypt(dz, make([]byte, 8))
	psk := hx(t, "6bc1bee22e409f96e93d7e117393172a")
	h := sha1.Sum(psk) //nolint:gosec // check value
	for _, c := range []struct {
		m    string
		key  []byte
		want []byte
	}{
		{keystore.KCVAESZero, aesKey, enc(make([]byte, 16))},
		{keystore.KCVAES01, aesKey, enc(bytes.Repeat([]byte{1}, 16))},
		{keystore.KCVDESZero, desKey, dz[:3]},
		{keystore.KCVSHA1, psk, h[:3]},
	} {
		v, err := keystore.KCV(c.m, c.key)
		if err != nil || !bytes.Equal(v, c.want) {
			t.Fatalf("%s: %X %v, want %X", c.m, v, err, c.want)
		}
	}
}

func TestTransportUnwrap(t *testing.T) {
	tk := hx(t, "2b7e151628aed2a6abf7158809cf4f3c")
	key := hx(t, "6bc1bee22e409f96e93d7e117393172a") // FIPS-197/SP 800-38A block
	ct := hx(t, "3ad77bb40d7a3660a89ecaf32466ef97")  // AES-128-ECB of it under tk
	got, err := keystore.TransportKeys{"vendor": tk}.UnwrapTransport("vendor", keystore.TransportAESECB, ct)
	if err != nil || !bytes.Equal(got, key) {
		t.Fatalf("%X %v", got, err)
	}
	if _, err := (keystore.TransportKeys{}).UnwrapTransport("nope", keystore.TransportAESECB, ct); err == nil {
		t.Fatal("unknown transport key accepted")
	}
	if _, err := (keystore.TransportKeys{"vendor": tk}).UnwrapTransport("vendor", keystore.TransportAESECB, ct[:15]); err == nil {
		t.Fatal("partial block accepted")
	}
}

type fixture struct {
	db      *gorm.DB
	ks      *keystore.Store
	profile uuid.UUID
	prefix  string
}

var fixSeq int

func newFixture(t *testing.T, transport keystore.TransportUnwrapper) *fixture {
	t.Helper()
	db := testdb.DB(t)
	fixSeq++
	f := &fixture{db: db, ks: keystore.NewStore(db, newWrapper(t), transport), prefix: fmt.Sprintf("89%07d%02d", time.Now().UnixNano()%1e7, fixSeq)}
	var pid string
	if err := db.Raw(`INSERT INTO profiles (name) VALUES (?) RETURNING id::text`, "ks-"+f.prefix).Scan(&pid).Error; err != nil {
		t.Fatal(err)
	}
	f.profile = uuid.MustParse(pid)
	return f
}

// cards inserts n cards and returns their ICCIDs (19 digits).
func (f *fixture) cards(t *testing.T, n int) []string {
	t.Helper()
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("%s%08d", f.prefix, i)
	}
	if err := f.db.Exec(`INSERT INTO cards (iccid, imsi, msisdn, profile_id)
		SELECT x, '001' || right(x, 12), right(x, 15), ? FROM unnest(?::text[]) AS x`, f.profile.String(), "{"+join(out)+"}").Error; err != nil {
		t.Fatal(err)
	}
	return out
}

func join(ss []string) string {
	var b bytes.Buffer
	for i, s := range ss {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(s)
	}
	return b.String()
}

// scp80 is a card's AES key set 1 (KIc, KID, KIK) from a seeded generator,
// with KCVs as a vendor file would carry them (AES of zeros).
func scp80(t *testing.T, r *mrand.ChaCha8, iccid string, line int) keystore.CardKeys {
	t.Helper()
	var keys []keystore.Key
	for kid, typ := range map[int]string{1: keystore.TypeKIc, 2: keystore.TypeKID, 3: keystore.TypeKIK} {
		v := make([]byte, 16)
		_, _ = r.Read(v)
		kcv, err := keystore.KCV(keystore.KCVAESZero, v)
		if err != nil {
			t.Fatal(err)
		}
		keys = append(keys, keystore.Key{KID: kid, Type: typ, Algorithm: keystore.AlgAES, Value: v, KCV: kcv, Line: line})
	}
	return keystore.CardKeys{ICCID: iccid, Line: line, Keysets: []keystore.Keyset{{KVN: 1, Keys: keys}}}
}

func TestImportThousandsOfCards(t *testing.T) {
	f := newFixture(t, nil)
	iccids := f.cards(t, 1500)
	r := mrand.NewChaCha8([32]byte{1})
	b := keystore.ImportBatch{Source: "vendor-out.txt", CreatedBy: "test"}
	for i, iccid := range iccids {
		b.Cards = append(b.Cards, scp80(t, r, iccid, i+2))
	}
	start := time.Now()
	res, err := f.ks.ImportCards(context.Background(), b, keystore.ImportOptions{VerifyKCV: true})
	if err != nil {
		t.Fatalf("%v %+v", err, res.Errors)
	}
	t.Logf("1500 cards / 4500 keys in %v", time.Since(start))
	if res.Cards != 1500 || res.Keys != 4500 || res.Inserted != 4500 || res.BatchID == "" {
		t.Fatalf("result %+v", res)
	}
	// Stored wrapped, decrypted back for the executor.
	var stored []byte
	f.db.Raw(`SELECT k.wrapped_key FROM card_keys k JOIN cards c ON c.id = k.card_id WHERE c.iccid = ? AND kid = 1`, iccids[7]).Scan(&stored)
	want := b.Cards[7].Keysets[0].Keys
	var kic []byte
	for _, k := range want {
		if k.Type == keystore.TypeKIc {
			kic = k.Value
		}
	}
	if len(stored) == 0 || bytes.Contains(stored, kic) {
		t.Fatal("key stored in clear")
	}
	var cardID string
	f.db.Raw(`SELECT id::text FROM cards WHERE iccid = ?`, iccids[7]).Scan(&cardID)
	m, err := f.ks.GetKeys(context.Background(), cardID)
	if err != nil {
		t.Fatal(err)
	}
	gotKIc, _, err := m.SCP80(1, 1)
	if err != nil || !bytes.Equal(gotKIc, kic) {
		t.Fatalf("round trip: %v", err)
	}
	infos, _ := f.ks.Infos(context.Background(), nil, uuid.MustParse(cardID))
	if len(infos) != 3 || infos[0].KCVSource != "received" || infos[0].KCVMethod != keystore.KCVAESZero ||
		infos[0].SourceFile == nil || *infos[0].SourceFile != "vendor-out.txt" || infos[0].SourceLine == nil || *infos[0].SourceLine != 9 ||
		infos[0].ImportBatchID == nil || *infos[0].ImportBatchID != res.BatchID {
		t.Fatalf("info %+v", infos[0])
	}

	// Insert-only refuses the same keys again; upsert replaces them.
	res, err = f.ks.ImportCards(context.Background(), keystore.ImportBatch{Source: "again", Cards: b.Cards[:2]}, keystore.ImportOptions{})
	if !errors.Is(err, keystore.ErrImportRejected) || res.ErrorCount != 6 {
		t.Fatalf("insert-only over existing: %v %+v", err, res)
	}
	res, err = f.ks.ImportCards(context.Background(), keystore.ImportBatch{Source: "again", Cards: b.Cards[:2]}, keystore.ImportOptions{Mode: keystore.ModeUpsert})
	if err != nil || res.Updated != 6 || res.Results[0].Status != "updated" {
		t.Fatalf("upsert: %v %+v", err, res)
	}
}

func TestImportRollsBackOnOneBadKCV(t *testing.T) {
	f := newFixture(t, nil)
	iccids := f.cards(t, 1000)
	r := mrand.NewChaCha8([32]byte{2})
	b := keystore.ImportBatch{Source: "bad.txt"}
	for i, iccid := range iccids {
		b.Cards = append(b.Cards, scp80(t, r, iccid, i+2))
	}
	b.Cards[730].Keysets[0].Keys[1].KCV = []byte{0, 0, 0}
	res, err := f.ks.ImportCards(context.Background(), b, keystore.ImportOptions{VerifyKCV: true})
	if !errors.Is(err, keystore.ErrImportRejected) {
		t.Fatalf("accepted: %v", err)
	}
	if res.ErrorCount != 1 || res.Errors[0].Line != 732 || res.Errors[0].ICCID != iccids[730] || res.Errors[0].Message != "KCV mismatch" {
		t.Fatalf("errors %+v", res.Errors)
	}
	if res.Results[730].Status != "rejected" || res.Results[0].Status != "inserted" {
		t.Fatalf("per-card %+v %+v", res.Results[730], res.Results[0])
	}
	var n int64
	f.db.Raw(`SELECT count(*) FROM card_keys k JOIN cards c ON c.id = k.card_id WHERE c.iccid LIKE ?`, f.prefix+"%").Scan(&n)
	if n != 0 {
		t.Fatalf("%d keys written by a rejected batch", n)
	}
	for _, e := range res.Errors {
		for _, c := range b.Cards {
			for _, k := range c.Keysets[0].Keys {
				if bytes.Contains([]byte(e.Message), []byte(hex.EncodeToString(k.Value))) {
					t.Fatal("key material in an error")
				}
			}
		}
	}

	// Dry run of the fixed batch: valid, nothing written.
	b.Cards[730].Keysets[0].Keys[1].KCV = nil
	res, err = f.ks.ImportCards(context.Background(), b, keystore.ImportOptions{DryRun: true})
	if err != nil || !res.DryRun || res.Inserted != 3000 || res.BatchID != "" {
		t.Fatalf("dry run %v %+v", err, res)
	}
	f.db.Raw(`SELECT count(*) FROM card_keys k JOIN cards c ON c.id = k.card_id WHERE c.iccid LIKE ?`, f.prefix+"%").Scan(&n)
	if n != 0 {
		t.Fatal("dry run wrote keys")
	}
}

func TestImportLineErrors(t *testing.T) {
	f := newFixture(t, keystore.TransportKeys{"tk1": hx(t, "2b7e151628aed2a6abf7158809cf4f3c")})
	iccids := f.cards(t, 2)
	psk := hx(t, "6bc1bee22e409f96e93d7e117393172a")
	b := keystore.ImportBatch{Source: "mixed", Cards: []keystore.CardKeys{
		{ICCID: iccids[0], Line: 10, Keysets: []keystore.Keyset{{KVN: 0x40, Keys: []keystore.Key{
			{KID: 1, Type: keystore.TypePSK, Wrapped: &keystore.TransportWrapped{TransportKeyRef: "tk1", Alg: keystore.TransportAESECB,
				Ciphertext: hx(t, "3ad77bb40d7a3660a89ecaf32466ef97")}, Line: 11},
			{KID: 2, Type: keystore.TypeDEK, Value: make([]byte, 15), Line: 12},
			{KID: 3, Type: keystore.TypeKIc, Value: make([]byte, 16), Line: 13},
		}}}},
		{ICCID: "8999999999999999999", Line: 20, Keysets: []keystore.Keyset{{KVN: 1, Keys: []keystore.Key{{KID: 1, Type: keystore.TypeKIc, Algorithm: "des", Value: make([]byte, 16)}}}}},
		{ICCID: iccids[1], IMSI: "001019999999999", Line: 30, Keysets: []keystore.Keyset{{KVN: 1, Keys: []keystore.Key{{KID: 1, Type: keystore.TypeKIc, Algorithm: "des", Value: make([]byte, 16)}}}}},
		{ICCID: iccids[0], Line: 40},
	}}
	res, err := f.ks.ImportCards(context.Background(), b, keystore.ImportOptions{})
	if !errors.Is(err, keystore.ErrImportRejected) {
		t.Fatal(err)
	}
	lines := map[int]bool{}
	for _, e := range res.Errors {
		lines[e.Line] = true
	}
	for _, l := range []int{12, 13, 20, 30, 40} {
		if !lines[l] {
			t.Errorf("no error at line %d: %+v", l, res.Errors)
		}
	}
	if lines[11] {
		t.Errorf("transport-wrapped PSK rejected: %+v", res.Errors)
	}
	_ = psk
}

func TestAADSwapDetected(t *testing.T) {
	f := newFixture(t, nil)
	iccids := f.cards(t, 2)
	r := mrand.NewChaCha8([32]byte{3})
	b := keystore.ImportBatch{Source: "swap", Cards: []keystore.CardKeys{scp80(t, r, iccids[0], 1), scp80(t, r, iccids[1], 2)}}
	if _, err := f.ks.ImportCards(context.Background(), b, keystore.ImportOptions{}); err != nil {
		t.Fatal(err)
	}
	var ids []string
	f.db.Raw(`SELECT id::text FROM cards WHERE iccid IN ? ORDER BY iccid`, iccids).Scan(&ids)
	ctx := context.Background()
	// Card B's KIc row gets card A's wrapped KIc: same master key, other row.
	if err := f.db.Exec(`UPDATE card_keys SET wrapped_key = (SELECT wrapped_key FROM card_keys WHERE card_id = ? AND kvn = 1 AND kid = 1)
		WHERE card_id = ? AND kvn = 1 AND kid = 1`, ids[0], ids[1]).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := f.ks.GetKeys(ctx, ids[1]); !errors.Is(err, keystore.ErrUnwrap) {
		t.Fatalf("swapped row decrypted: %v", err)
	}
	// Within one card: the KID row gets the KIc value (same card, other KID).
	if err := f.db.Exec(`UPDATE card_keys SET wrapped_key = (SELECT wrapped_key FROM card_keys WHERE card_id = ? AND kvn = 1 AND kid = 1)
		WHERE card_id = ? AND kvn = 1 AND kid = 2`, ids[0], ids[0]).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := f.ks.GetKeys(ctx, ids[0]); !errors.Is(err, keystore.ErrUnwrap) {
		t.Fatalf("KID swap decrypted: %v", err)
	}
	// A type change on the row breaks it too.
	if err := f.db.Exec(`UPDATE card_keys SET key_type = 'scp80_kik', kid = 4 WHERE card_id = ? AND kid = 3`, ids[1]).Error; err != nil {
		t.Fatal(err)
	}
	if _, err := f.ks.Value(ctx, keystore.KeyRef{CardID: ids[1], KVN: 1, KID: 4}, keystore.TypeKIK); !errors.Is(err, keystore.ErrUnwrap) {
		t.Fatalf("moved row decrypted: %v", err)
	}
}

func TestSCP80KeysOverProfileSets(t *testing.T) {
	kic, kid, kek := make([]byte, 16), make([]byte, 16), make([]byte, 16)
	keys := keystore.SCP80Keys([]keystore.ProfileKeyset{{KVN: 1, KIcAlg: "aes"}, {KVN: 2, KIDAlg: "des"}}, kic, kid, kek)
	got := map[string]bool{}
	for _, k := range keys {
		got[fmt.Sprintf("%d/%d/%s/%s", k.KVN, k.KID, k.Type, k.Algorithm)] = true
	}
	for _, w := range []string{"1/1/scp80_kic/aes", "1/3/scp80_kik/aes", "2/2/scp80_kid/des"} {
		if !got[w] {
			t.Errorf("missing %s in %v", w, got)
		}
	}
	if len(keys) != 3 {
		t.Errorf("%d keys", len(keys))
	}
}
