package scp81

import (
	"context"
	"encoding/hex"

	"go.uber.org/zap"

	"ota-platform/internal/keystore"
)

// PSKCheck is the outcome of resolving one PSK identity of a card.
type PSKCheck struct {
	KVN   int    `json:"kvn"`
	KID   int    `json:"kid"`
	OK    bool   `json:"ok"`
	KCV   string `json:"kcv,omitempty"` // method sha1, as of stored PSKs
	Error string `json:"error,omitempty"`
}

// CheckPSK resolves each identity of a card as the key service would for the
// terminator. The PSK itself is not returned.
func (m *Manager) CheckPSK(ctx context.Context, cardID string) ([]PSKCheck, error) {
	var rows []struct {
		LookupKey []byte
		Identity  []byte
		KVN       int `gorm:"column:kvn"`
		KID       int `gorm:"column:kid"`
	}
	if err := m.store.db.WithContext(ctx).Raw(`SELECT lookup_key, identity, kvn, kid FROM scp81_identities WHERE card_id = ? ORDER BY kvn, kid`,
		cardID).Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]PSKCheck, 0, len(rows))
	for _, r := range rows {
		c := PSKCheck{KVN: r.KVN, KID: r.KID}
		match, err := m.psk.ResolvePSK(ctx, r.LookupKey, r.Identity)
		if err == nil {
			var kcv []byte
			if kcv, err = keystore.KCV(keystore.KCVSHA1, match.PSK); err == nil {
				c.OK, c.KCV = true, hex.EncodeToString(kcv)
			}
			clear(match.PSK)
		}
		if err != nil {
			m.logger.Info("scp81: PSK check failed", zap.String("card_id", cardID), zap.Error(err))
			c.Error = err.Error()
		}
		out = append(out, c)
	}
	return out, nil
}
