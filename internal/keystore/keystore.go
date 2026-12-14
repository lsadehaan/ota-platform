package keystore

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// SCP80Keyset is one SCP80 key set of a card (TS 102 225): KIc, KID and
// optionally KIK, in clear.
type SCP80Keyset struct {
	KIc []byte
	KID []byte
	KIK []byte
}

// CardKeyMaterial holds a card's active SCP80 key sets by KVN and the card
// data the executor needs with them. KVN is the card's own key set (cards.kvn):
// every OTA SMS to the card is secured with it.
type CardKeyMaterial struct {
	Keysets   map[byte]*SCP80Keyset
	KVN       byte
	ProfileID string
	MSISDN    string
}

// SCP80 returns the KIc and KID of the card's key set.
func (m *CardKeyMaterial) SCP80() (kic, kid []byte, err error) {
	ks, ok := m.Keysets[m.KVN]
	if !ok || len(ks.KIc) == 0 || len(ks.KID) == 0 {
		return nil, nil, fmt.Errorf("keystore: the card has no active KIc and KID in its key set %02X", m.KVN)
	}
	return ks.KIc, ks.KID, nil
}

// KeyStore retrieves key material for a card.
type KeyStore interface {
	GetKeys(ctx context.Context, cardID string) (*CardKeyMaterial, error)
}

// GetKeys implements KeyStore: the card's active SCP80 keys, unwrapped.
func (s *Store) GetKeys(ctx context.Context, cardID string) (*CardKeyMaterial, error) {
	m, err := s.LoadMany(ctx, []string{cardID})
	if err != nil {
		return nil, err
	}
	km, ok := m[cardID]
	if !ok {
		return nil, fmt.Errorf("keystore: card %s not found", cardID)
	}
	return km, nil
}

// LoadMany returns the key material of the given cards (unknown IDs are
// left out), with one query for the cards and one for their keys.
func (s *Store) LoadMany(ctx context.Context, cardIDs []string) (map[string]*CardKeyMaterial, error) {
	ids := make([]string, 0, len(cardIDs))
	for _, id := range cardIDs {
		if _, err := uuid.Parse(id); err == nil {
			ids = append(ids, id)
		}
	}
	out := make(map[string]*CardKeyMaterial, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	arr := "{" + strings.Join(ids, ",") + "}"
	var cards []struct {
		ID        uuid.UUID `gorm:"column:id"`
		KVN       int       `gorm:"column:kvn"`
		ProfileID string    `gorm:"column:profile_id"`
		MSISDN    string    `gorm:"column:msisdn"`
	}
	if err := s.db.WithContext(ctx).Raw(`SELECT id, kvn, profile_id::text AS profile_id, msisdn FROM cards WHERE id = ANY(?::uuid[])`, arr).
		Scan(&cards).Error; err != nil {
		return nil, fmt.Errorf("keystore: load cards: %w", err)
	}
	for _, c := range cards {
		out[c.ID.String()] = &CardKeyMaterial{Keysets: map[byte]*SCP80Keyset{}, KVN: byte(c.KVN), ProfileID: c.ProfileID, MSISDN: c.MSISDN}
	}
	var rows []keyRow
	if err := s.db.WithContext(ctx).Raw(`SELECT `+keyColumns+` FROM card_keys
		WHERE card_id = ANY(?::uuid[]) AND status = 'active' AND key_type IN ('scp80_kic', 'scp80_kid', 'scp80_kik')`, arr).
		Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("keystore: load card keys: %w", err)
	}
	for i := range rows {
		r := &rows[i]
		m := out[r.CardID.String()]
		if m == nil {
			continue
		}
		v, err := s.unwrapRow(r)
		if err != nil {
			return nil, err
		}
		ks := m.Keysets[byte(r.KVN)]
		if ks == nil {
			ks = &SCP80Keyset{}
			m.Keysets[byte(r.KVN)] = ks
		}
		switch r.KeyType {
		case TypeKIc:
			ks.KIc = v
		case TypeKID:
			ks.KID = v
		case TypeKIK:
			ks.KIK = v
		}
	}
	return out, nil
}

// ProfileAlgorithms returns the KIc and KID algorithms (des or aes) of the
// profile's first application, "" when it has none.
func ProfileAlgorithms(ctx context.Context, db *gorm.DB, profileID uuid.UUID) (kicAlg, kidAlg string, err error) {
	var apps []struct {
		KIcAlg string `gorm:"column:kic_algo"`
		KIDAlg string `gorm:"column:kid_algo"`
	}
	if err := db.WithContext(ctx).Raw(`SELECT kic_algo, kid_algo FROM applications WHERE profile_id = ? ORDER BY name LIMIT 1`,
		profileID.String()).Scan(&apps).Error; err != nil {
		return "", "", err
	}
	if len(apps) == 0 {
		return "", "", nil
	}
	return strings.ToLower(apps[0].KIcAlg), strings.ToLower(apps[0].KIDAlg), nil
}

// SCP80Set lays a card's KIc, KID and KIK (each optional: nil = leave out)
// into its key set kvn at key identifiers 1, 2 and 3. The algorithm is the
// given one (the profile's application), else it follows from the key length
// (DES for 8, 16 and 24 bytes, AES for 32).
func SCP80Set(kvn byte, kicAlg, kidAlg string, kic, kid, kik []byte) []KeyValue {
	alg := func(a string, n int) string {
		if a == AlgAES || a == AlgDES {
			return a
		}
		if n == 32 {
			return AlgAES
		}
		return AlgDES
	}
	var out []KeyValue
	if kic != nil {
		out = append(out, KeyValue{KVN: kvn, KID: KIDKIc, Type: TypeKIc, Algorithm: alg(kicAlg, len(kic)), Value: kic})
	}
	if kid != nil {
		out = append(out, KeyValue{KVN: kvn, KID: KIDKID, Type: TypeKID, Algorithm: alg(kidAlg, len(kid)), Value: kid})
	}
	if kik != nil {
		out = append(out, KeyValue{KVN: kvn, KID: KIDKIK, Type: TypeKIK, Algorithm: alg(kicAlg, len(kik)), Value: kik})
	}
	return out
}
