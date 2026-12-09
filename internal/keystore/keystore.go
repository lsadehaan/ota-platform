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
// data the executor needs with them.
type CardKeyMaterial struct {
	Keysets   map[byte]*SCP80Keyset
	ProfileID string
	MSISDN    string
}

// SCP80 returns the KIc of key set kicSet and the KID of key set kidSet
// (an application's kic_keyset_id and kid_keyset_id).
func (m *CardKeyMaterial) SCP80(kicSet, kidSet byte) (kic, kid []byte, err error) {
	ks, ok := m.Keysets[kicSet]
	if !ok || len(ks.KIc) == 0 {
		return nil, nil, fmt.Errorf("keystore: the card has no KIc in key set %d", kicSet)
	}
	kd, ok := m.Keysets[kidSet]
	if !ok || len(kd.KID) == 0 {
		return nil, nil, fmt.Errorf("keystore: the card has no KID in key set %d", kidSet)
	}
	return ks.KIc, kd.KID, nil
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
		ProfileID string    `gorm:"column:profile_id"`
		MSISDN    string    `gorm:"column:msisdn"`
	}
	if err := s.db.WithContext(ctx).Raw(`SELECT id, profile_id::text AS profile_id, msisdn FROM cards WHERE id = ANY(?::uuid[])`, arr).
		Scan(&cards).Error; err != nil {
		return nil, fmt.Errorf("keystore: load cards: %w", err)
	}
	for _, c := range cards {
		out[c.ID.String()] = &CardKeyMaterial{Keysets: map[byte]*SCP80Keyset{}, ProfileID: c.ProfileID, MSISDN: c.MSISDN}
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

// ProfileKeyset is a key set an application of a profile uses, with the
// algorithm it uses it with.
type ProfileKeyset struct {
	KVN    byte
	KIcAlg string // des or aes, "" if no application ciphers with this set
	KIDAlg string
}

// ProfileKeysets returns the SCP80 key sets the profile's applications use
// (kic_keyset_id, kid_keyset_id). A profile without applications gets key
// set 1 with no algorithm.
func ProfileKeysets(ctx context.Context, db *gorm.DB, profileID uuid.UUID) ([]ProfileKeyset, error) {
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
	var out []ProfileKeyset
	get := func(kvn int) *ProfileKeyset {
		for i := range out {
			if int(out[i].KVN) == kvn {
				return &out[i]
			}
		}
		out = append(out, ProfileKeyset{KVN: byte(kvn)})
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
		out = append(out, ProfileKeyset{KVN: 1})
	}
	return out, nil
}

// SCP80Keys lays a card's KIc, KID and KIK (each optional: nil = leave out)
// over the key sets its profile uses: the KIc and KIK in every set an
// application ciphers with, the KID in every set one signs with. The algorithm comes from the
// application, else from the key length (DES for 8, 16 and 24 bytes, AES for
// 32).
func SCP80Keys(sets []ProfileKeyset, kic, kid, kik []byte) []KeyValue {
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
	for _, s := range sets {
		cipherSet := s.KIcAlg != "" || (s.KIcAlg == "" && s.KIDAlg == "")
		signSet := s.KIDAlg != "" || (s.KIcAlg == "" && s.KIDAlg == "")
		if cipherSet && kic != nil {
			out = append(out, KeyValue{KVN: s.KVN, KID: KIDKIc, Type: TypeKIc, Algorithm: alg(s.KIcAlg, len(kic)), Value: kic})
		}
		if cipherSet && kik != nil {
			out = append(out, KeyValue{KVN: s.KVN, KID: KIDKIK, Type: TypeKIK, Algorithm: alg(s.KIcAlg, len(kik)), Value: kik})
		}
		if signSet && kid != nil {
			out = append(out, KeyValue{KVN: s.KVN, KID: KIDKID, Type: TypeKID, Algorithm: alg(s.KIDAlg, len(kid)), Value: kid})
		}
	}
	return out
}
