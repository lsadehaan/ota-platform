package migrate

import (
	"context"
	"fmt"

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
	sets := map[uuid.UUID][]keystore.ProfileKeyset{}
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
				if ps, err = keystore.ProfileKeysets(ctx, tx, r.ProfileID); err != nil {
					return err
				}
				sets[r.ProfileID] = ps
			}
			if len(r.EncKey) == 0 && len(r.KEK) > 0 {
				return fmt.Errorf("card %s has a KEK but no KIc", r.ID)
			}
			keys := keystore.SCP80Keys(ps, nilIfEmpty(r.EncKey), nilIfEmpty(r.AuthKey), nilIfEmpty(r.KEK))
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
