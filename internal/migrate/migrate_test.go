package migrate_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"os"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"ota-platform/internal/keystore"
	"ota-platform/internal/migrate"
	"ota-platform/internal/testdb"
)

func TestMain(m *testing.M) { os.Exit(testdb.Main(m)) }

var errRollback = errors.New("rollback")

// The step runs on a schema that still has the plaintext columns (re-added
// inside a transaction that is rolled back at the end).
func TestEncryptCardKeys(t *testing.T) {
	db := testdb.DB(t)
	steps, err := migrate.Steps()
	if err != nil {
		t.Fatal(err)
	}
	var encryptCardKeys func(context.Context, *gorm.DB, migrate.Env) error
	for i, s := range steps {
		if s.Name == "006_keystore_encrypt" {
			encryptCardKeys = s.Run
			if steps[i-1].Name != "006_keystore.up.sql" || steps[i+1].Name != "007_scp81.up.sql" {
				t.Fatalf("step order: %s, %s", steps[i-1].Name, steps[i+1].Name)
			}
		}
	}
	mk := make([]byte, 32)
	_, _ = rand.Read(mk)
	w, err := keystore.NewSoftwareWrapper(mk)
	if err != nil {
		t.Fatal(err)
	}
	kic := bytes.Repeat([]byte{0x11}, 16)
	kid := bytes.Repeat([]byte{0x22}, 16)
	kek := bytes.Repeat([]byte{0x33}, 16)
	ctx := context.Background()
	err = db.Transaction(func(tx *gorm.DB) error {
		must := func(err error) {
			t.Helper()
			if err != nil {
				t.Fatal(err)
			}
		}
		must(tx.Exec(`ALTER TABLE cards ADD COLUMN enc_key BYTEA, ADD COLUMN auth_key BYTEA, ADD COLUMN kek BYTEA`).Error)
		// Applications named their key sets until migration 014.
		must(tx.Exec(`ALTER TABLE applications ADD COLUMN kic_keyset_id SMALLINT NOT NULL DEFAULT 1, ADD COLUMN kid_keyset_id SMALLINT NOT NULL DEFAULT 1`).Error)
		var pid, cardA, cardB string
		must(tx.Raw(`INSERT INTO profiles (name) VALUES ('mig-step') RETURNING id::text`).Scan(&pid).Error)
		// Applications cipher with key set 2 and sign with key set 3.
		must(tx.Exec(`INSERT INTO applications (profile_id, name, tar, kic_algo, kic_keyset_id, kid_algo, kid_keyset_id)
			VALUES (?, 'rfm', '\xb00010', 'AES', 2, 'AES', 3)`, pid).Error)
		must(tx.Raw(`INSERT INTO cards (iccid, imsi, msisdn, profile_id, enc_key, auth_key, kek)
			VALUES ('8999000000000000011', '001010000000011', '999000011', ?, ?, ?, ?) RETURNING id::text`, pid, kic, kid, kek).Scan(&cardA).Error)
		must(tx.Raw(`INSERT INTO cards (iccid, imsi, msisdn, profile_id)
			VALUES ('8999000000000000012', '001010000000012', '999000012', ?) RETURNING id::text`, pid).Scan(&cardB).Error)

		if err := encryptCardKeys(ctx, tx, migrate.Env{}); err == nil {
			t.Fatal("ran without a master key while plaintext keys exist")
		}
		must(encryptCardKeys(ctx, tx, migrate.Env{Keys: func(tx *gorm.DB) (*keystore.Store, error) { return keystore.NewStore(tx, w, nil), nil }}))

		var cols int64
		must(tx.Raw(`SELECT count(*) FROM information_schema.columns WHERE table_name = 'cards' AND column_name IN ('enc_key', 'auth_key', 'kek')`).Scan(&cols).Error)
		if cols != 0 {
			t.Fatal("plaintext columns not dropped")
		}
		ks := keystore.NewStore(tx, w, nil)
		infos, err := ks.Infos(ctx, tx, uuid.MustParse(cardA))
		must(err)
		got := map[[2]int]string{}
		for _, i := range infos {
			got[[2]int{i.KVN, i.KID}] = i.Type + "/" + i.Algorithm + "/" + *i.SourceFile
		}
		want := map[[2]int]string{
			{2, 1}: "scp80_kic/aes/migration:006", {2, 3}: "scp80_kik/aes/migration:006", {3, 2}: "scp80_kid/aes/migration:006",
		}
		if len(got) != len(want) {
			t.Fatalf("keys %v", got)
		}
		for k, v := range want {
			if got[k] != v {
				t.Fatalf("keys %v", got)
			}
		}
		m, err := ks.LoadMany(ctx, []string{cardA, cardB})
		must(err)
		if sets := m[cardA].Keysets; !bytes.Equal(sets[2].KIc, kic) || !bytes.Equal(sets[3].KID, kid) || !bytes.Equal(sets[2].KIK, kek) {
			t.Fatal("round trip")
		}
		if len(m[cardB].Keysets) != 0 {
			t.Fatal("keys for a card without any")
		}
		// Idempotent: a second run finds no columns.
		must(encryptCardKeys(ctx, tx, migrate.Env{}))
		return errRollback
	})
	if !errors.Is(err, errRollback) {
		t.Fatal(err)
	}
}
