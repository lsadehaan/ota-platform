package migrate

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"ota-platform/internal/keystore"
)

// encryptCardKeys moves the plaintext SCP80 keys of cards (enc_key = KIc,
// auth_key = KID, kek = KIK) into card_keys, wrapped under the master key,
// over the key sets the card's profile uses, then drops the columns. The old
// values stay in dead row versions until the table is vacuumed: run VACUUM
// FULL cards afterwards (docs/scp81.md).
func encryptCardKeys(ctx context.Context, tx *gorm.DB, env Env) error {
	var cols int64
	if err := tx.Raw(`SELECT count(*) FROM information_schema.columns
		WHERE table_schema = current_schema() AND table_name = 'cards' AND column_name IN ('enc_key', 'auth_key', 'kek')`).
		Scan(&cols).Error; err != nil {
		return err
	}
	if cols == 0 {
		return nil
	}
	var n int64
	if err := tx.Raw(`SELECT count(*) FROM cards WHERE enc_key IS NOT NULL OR auth_key IS NOT NULL OR kek IS NOT NULL`).Scan(&n).Error; err != nil {
		return err
	}
	if n > 0 {
		if env.Keys == nil {
			return fmt.Errorf("%d cards have plaintext keys to encrypt: set OTA_KEYSTORE_MASTER_KEY or OTA_KEYSTORE_MASTER_KEY_FILE", n)
		}
		ks, err := env.Keys(tx)
		if err != nil {
			return err
		}
		if err := moveKeys(ctx, tx, ks); err != nil {
			return err
		}
		if env.Logger != nil {
			env.Logger.Info("card keys encrypted into card_keys", zap.Int64("cards", n))
		}
	}
	return tx.Exec(`ALTER TABLE cards DROP COLUMN IF EXISTS enc_key, DROP COLUMN IF EXISTS auth_key, DROP COLUMN IF EXISTS kek`).Error
}

func moveKeys(ctx context.Context, tx *gorm.DB, ks *keystore.Store) error {
	sets := map[uuid.UUID][]profileKeyset{}
	after := uuid.Nil
	for {
		var rows []struct {
			ID        uuid.UUID `gorm:"column:id"`
			ProfileID uuid.UUID `gorm:"column:profile_id"`
			EncKey    []byte    `gorm:"column:enc_key"`
			AuthKey   []byte    `gorm:"column:auth_key"`
			KEK       []byte    `gorm:"column:kek"`
		}
		if err := tx.Raw(`SELECT id, profile_id, enc_key, auth_key, kek FROM cards
			WHERE id > ? AND (enc_key IS NOT NULL OR auth_key IS NOT NULL OR kek IS NOT NULL) ORDER BY id LIMIT 1000`,
			after.String()).Scan(&rows).Error; err != nil {
			return err
		}
		if len(rows) == 0 {
			return nil
		}
		for i := range rows {
			r := &rows[i]
			ps, ok := sets[r.ProfileID]
			if !ok {
				var err error
				if ps, err = profileKeysets(ctx, tx, r.ProfileID); err != nil {
					return err
				}
				sets[r.ProfileID] = ps
			}
			if len(r.EncKey) == 0 && len(r.KEK) > 0 {
				return fmt.Errorf("card %s has a KEK but no KIc", r.ID)
			}
			keys := scp80Keys(ps, nilIfEmpty(r.EncKey), nilIfEmpty(r.AuthKey), nilIfEmpty(r.KEK))
			err := ks.PutKeys(ctx, tx, r.ID, "migration:006", keys)
			clear(r.EncKey)
			clear(r.AuthKey)
			clear(r.KEK)
			if err != nil {
				return fmt.Errorf("card %s: %w", r.ID, err)
			}
			after = r.ID
		}
	}
}

func nilIfEmpty(b []byte) []byte {
	if len(b) == 0 {
		return nil
	}
	return b
}

// profileKeyset is a key set an application of a profile used at migration
// 006, when applications named their key sets (kic_keyset_id, kid_keyset_id;
// migration 014 gives each card its own key set instead).
type profileKeyset struct {
	KVN    byte
	KIcAlg string // des or aes, "" if no application ciphers with this set
	KIDAlg string
}

// profileKeysets returns the SCP80 key sets the profile's applications use.
// A profile without applications gets key set 1 with no algorithm.
func profileKeysets(ctx context.Context, db *gorm.DB, profileID uuid.UUID) ([]profileKeyset, error) {
	var apps []struct {
		KIcSet int    `gorm:"column:kic_keyset_id"`
		KIcAlg string `gorm:"column:kic_algo"`
		KIDSet int    `gorm:"column:kid_keyset_id"`
		KIDAlg string `gorm:"column:kid_algo"`
	}
	if err := db.WithContext(ctx).Raw(`SELECT kic_keyset_id, kic_algo, kid_keyset_id, kid_algo FROM applications WHERE profile_id = ? ORDER BY name`,
		profileID.String()).Scan(&apps).Error; err != nil {
		return nil, err
	}
	var out []profileKeyset
	get := func(kvn int) *profileKeyset {
		for i := range out {
			if int(out[i].KVN) == kvn {
				return &out[i]
			}
		}
		out = append(out, profileKeyset{KVN: byte(kvn)})
		return &out[len(out)-1]
	}
	for _, a := range apps {
		if p := get(a.KIcSet); p.KIcAlg == "" {
			p.KIcAlg = strings.ToLower(a.KIcAlg)
		}
		if p := get(a.KIDSet); p.KIDAlg == "" {
			p.KIDAlg = strings.ToLower(a.KIDAlg)
		}
	}
	if len(out) == 0 {
		out = append(out, profileKeyset{KVN: 1})
	}
	return out, nil
}

// scp80Keys lays a card's KIc, KID and KIK over the key sets its profile
// used: the KIc and KIK in every set an application ciphered with, the KID in
// every set one signed with.
func scp80Keys(sets []profileKeyset, kic, kid, kik []byte) []keystore.KeyValue {
	var out []keystore.KeyValue
	for _, s := range sets {
		cipherSet := s.KIcAlg != "" || s.KIDAlg == ""
		signSet := s.KIDAlg != "" || s.KIcAlg == ""
		if cipherSet && kic != nil {
			out = append(out, keystore.SCP80Set(s.KVN, s.KIcAlg, "", kic, nil, nil)...)
		}
		if cipherSet && kik != nil {
			out = append(out, keystore.SCP80Set(s.KVN, s.KIcAlg, "", nil, nil, kik)...)
		}
		if signSet && kid != nil {
			out = append(out, keystore.SCP80Set(s.KVN, "", s.KIDAlg, nil, kid, nil)...)
		}
	}
	return out
}
