// Package keyrotation changes the SCP80 key set of cards over SMS: a
// key_rotation campaign sends each card a PUT KEY (GlobalPlatform 11.8) that
// replaces key set FromKVN with the card's pending key set ToKVN (KIc, KID,
// KIK at key identifiers 1, 2, 3). The key values are ciphered with the KIK
// of the key set that secures the command. When the card's answer carries
// the new key version and the check value of every key, the pending set
// becomes active and the old one retired.
//
// Key values are only read here to build the command and to compute check
// values; they are never logged or returned.
package keyrotation

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"ota-platform/internal/keystore"
	"ota-platform/pkg/globalplatform"
)

// CampaignType is the campaign type and template ID of a key rotation.
const CampaignType = "key_rotation"

// Where the new keys come from.
const (
	KeysGenerated = "generated" // made by the engine when the campaign was created
	KeysImported  = "imported"  // imported as a pending key set (key imports)
)

// Params are a key rotation's template parameters.
type Params struct {
	FromKVN int    `json:"from_kvn"`
	ToKVN   int    `json:"to_kvn"`
	NewKeys string `json:"new_keys"`
}

// ParseParams decodes and checks stored or requested parameters.
func ParseParams(raw json.RawMessage) (Params, error) {
	var p Params
	if err := json.Unmarshal(raw, &p); err != nil {
		return p, fmt.Errorf("key rotation parameters: %w", err)
	}
	return p, p.Check()
}

// Check validates the parameters.
func (p Params) Check() error {
	if p.FromKVN < 1 || p.FromKVN > 0x7F || p.ToKVN < 1 || p.ToKVN > 0x7F {
		return fmt.Errorf("from_kvn and to_kvn are key versions 1–127")
	}
	if p.FromKVN == p.ToKVN {
		return fmt.Errorf("to_kvn must differ from from_kvn: the new keys are loaded as a new key version")
	}
	if p.NewKeys != KeysGenerated && p.NewKeys != KeysImported {
		return fmt.Errorf("new_keys must be generated or imported")
	}
	return nil
}

// Summary describes the rotation for people.
func (p Params) Summary() string {
	how := "generated keys"
	if p.NewKeys == KeysImported {
		how = "imported keys"
	}
	return fmt.Sprintf("PUT KEY: key set %02X → %02X (%s)", p.FromKVN, p.ToKVN, how)
}

// setTypes are the key types of an SCP80 key set, by key identifier 1, 2, 3.
var setTypes = []string{keystore.TypeKIc, keystore.TypeKID, keystore.TypeKIK}

// Rotator builds the PUT KEY of a card and records the card's answer.
type Rotator struct {
	keys *keystore.Store
	db   *gorm.DB
}

// New returns a Rotator over the key store.
func New(keys *keystore.Store, db *gorm.DB) *Rotator {
	return &Rotator{keys: keys, db: db}
}

func gpType(alg string) (byte, error) {
	switch alg {
	case keystore.AlgDES:
		return globalplatform.KeyTypeDES, nil
	case keystore.AlgAES:
		return globalplatform.KeyTypeAES, nil
	}
	return 0, fmt.Errorf("a %s key cannot be loaded with PUT KEY here", alg)
}

// gpKCV is the check value the card answers for a key (GPCS 11.8.3): DES
// over 8 zero bytes, AES over 16 bytes '01'.
func gpKCV(alg string, key []byte) ([]byte, error) {
	if alg == keystore.AlgDES {
		return globalplatform.KCVDES(key)
	}
	return globalplatform.KCVAES(key)
}

func zero(keys []keystore.KeyValue) {
	for _, k := range keys {
		clear(k.Value)
	}
}

// pendingSet returns the card's pending key set kvn, checked to be a full
// SCP80 set (KIc, KID, KIK at 1, 2, 3). The caller zeroizes it.
func (r *Rotator) pendingSet(ctx context.Context, tx *gorm.DB, cardID uuid.UUID, kvn byte) ([]keystore.KeyValue, error) {
	keys, err := r.keys.Values(ctx, tx, cardID, kvn, []string{keystore.StatusPending}, setTypes)
	if err != nil {
		return nil, err
	}
	if len(keys) != 3 {
		zero(keys)
		return nil, fmt.Errorf("the card has no complete pending key set %02X (KIc, KID and KIK)", kvn)
	}
	for i, k := range keys {
		if int(k.KID) != i+1 || k.Type != setTypes[i] {
			zero(keys)
			return nil, fmt.Errorf("pending key set %02X must hold KIc, KID and KIK at key identifiers 1, 2 and 3", kvn)
		}
	}
	return keys, nil
}

// PutKey builds the card's PUT KEY: pending key set p.ToKVN replacing
// p.FromKVN, the values ciphered with the KIK of key set secureKVN (the set
// the command is secured with).
func (r *Rotator) PutKey(ctx context.Context, cardID string, fromKVN, toKVN, secureKVN byte) ([]byte, error) {
	id, err := uuid.Parse(cardID)
	if err != nil {
		return nil, err
	}
	keys, err := r.pendingSet(ctx, r.db, id, toKVN)
	if err != nil {
		return nil, err
	}
	defer zero(keys)
	kik, err := r.keys.Values(ctx, r.db, id, secureKVN, []string{keystore.StatusActive}, []string{keystore.TypeKIK})
	if err != nil {
		return nil, err
	}
	defer zero(kik)
	if len(kik) != 1 {
		return nil, fmt.Errorf("the card has no KIK in key set %02X to cipher the new keys", secureKVN)
	}
	req := &globalplatform.PutKeyRequest{OldKVN: fromKVN, NewKVN: toKVN, FirstKID: 1}
	switch kik[0].Algorithm {
	case keystore.AlgDES:
		if req.Cipher, err = globalplatform.CipherDES3ECB(kik[0].Value); err != nil {
			return nil, err
		}
	case keystore.AlgAES:
		req.DEK = kik[0].Value
	default:
		return nil, fmt.Errorf("the KIK of key set %02X is a %s key", secureKVN, kik[0].Algorithm)
	}
	for _, k := range keys {
		t, err := gpType(k.Algorithm)
		if err != nil {
			return nil, err
		}
		req.Keys = append(req.Keys, globalplatform.PutKeyComponent{Type: t, Value: k.Value})
	}
	return globalplatform.BuildPutKey(req)
}

// Confirm checks the card's answer to PUT KEY (response data: the new key
// version and the check value of every key, GPCS 11.8.3) against the pending
// set and, when they match, makes it the card's active set and retires
// fromKVN. problem says why the answer does not confirm the keys; err is a
// failure of the engine (nothing was changed).
func (r *Rotator) Confirm(ctx context.Context, cardID string, fromKVN, toKVN byte, responseData []byte) (problem string, err error) {
	id, err := uuid.Parse(cardID)
	if err != nil {
		return "", err
	}
	err = r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`SELECT 1 FROM card_keys WHERE card_id = ? AND kvn IN (?, ?) FOR UPDATE`, id, int(fromKVN), int(toKVN)).Error; err != nil {
			return err
		}
		keys, err := r.pendingSet(ctx, tx, id, toKVN)
		if err != nil {
			problem = err.Error()
			return nil
		}
		defer zero(keys)
		want := []byte{toKVN}
		for _, k := range keys {
			kcv, err := gpKCV(k.Algorithm, k.Value)
			if err != nil {
				return err
			}
			want = append(want, kcv...)
		}
		if !bytes.Equal(responseData, want) {
			problem = fmt.Sprintf("the card answered %s, not key version %02X with the check values of the pending keys",
				hexOrNothing(responseData), toKVN)
			return nil
		}
		res := tx.Exec(`UPDATE card_keys SET status = 'active', updated_at = now()
			WHERE card_id = ? AND kvn = ? AND status = 'pending' AND kid IN (1, 2, 3)`, id, int(toKVN))
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != 3 {
			return fmt.Errorf("activating key set %02X changed %d keys, not 3", toKVN, res.RowsAffected)
		}
		return tx.Exec(`UPDATE card_keys SET status = 'retired', updated_at = now() WHERE card_id = ? AND kvn = ? AND status = 'active'`,
			id, int(fromKVN)).Error
	})
	return problem, err
}

func hexOrNothing(b []byte) string {
	if len(b) == 0 {
		return "no data"
	}
	return hex.EncodeToString(b)
}

// Prepare readies the target cards of a key rotation campaign inside tx:
// every card needs an active SCP80 key set p.FromKVN with its KIK and no
// active keys at p.ToKVN. With generated keys the engine makes a new pending
// set p.ToKVN for each card (same algorithms and lengths as the old set);
// with imported keys each card must already have one. Retired keys at
// p.ToKVN are replaced. It returns the number
// of cards.
func (r *Rotator) Prepare(ctx context.Context, tx *gorm.DB, campaignID uuid.UUID, p Params) (int, error) {
	type cardRow struct {
		ID    uuid.UUID `gorm:"column:id"`
		ICCID string    `gorm:"column:iccid"`
	}
	var cards []cardRow
	if err := tx.WithContext(ctx).Raw(`SELECT c.id, c.iccid FROM campaign_targets t JOIN cards c ON c.id = t.card_id
		WHERE t.campaign_id = ? ORDER BY c.iccid`, campaignID).Scan(&cards).Error; err != nil {
		return 0, err
	}
	for _, c := range cards {
		infos, err := r.keys.Infos(ctx, tx, c.ID)
		if err != nil {
			return 0, err
		}
		old := map[int]keystore.KeyInfo{}
		for _, k := range infos {
			if k.KVN == p.ToKVN && k.Status == keystore.StatusActive {
				return 0, &CardError{ICCID: c.ICCID, Problem: fmt.Sprintf("already has active keys in key set %02X", p.ToKVN)}
			}
			// Generated keys never replace pending ones: another rotation or
			// a key import may be about to load them.
			if k.KVN == p.ToKVN && k.Status == keystore.StatusPending && p.NewKeys == KeysGenerated {
				return 0, &CardError{ICCID: c.ICCID, Problem: fmt.Sprintf("has pending keys in key set %02X already (use them with new_keys imported)", p.ToKVN)}
			}
			if k.KVN == p.FromKVN && k.Status == keystore.StatusActive {
				old[k.KID] = k
			}
		}
		for i, typ := range setTypes {
			if k, ok := old[i+1]; !ok || k.Type != typ {
				return 0, &CardError{ICCID: c.ICCID, Problem: fmt.Sprintf("has no active %s at key identifier %d of key set %02X", typ, i+1, p.FromKVN)}
			}
		}
		if p.NewKeys == KeysImported {
			keys, err := r.pendingSet(ctx, tx, c.ID, byte(p.ToKVN))
			if err != nil {
				return 0, &CardError{ICCID: c.ICCID, Problem: err.Error()}
			}
			for _, k := range keys {
				if _, err := gpType(k.Algorithm); err != nil {
					zero(keys)
					return 0, &CardError{ICCID: c.ICCID, Problem: err.Error()}
				}
			}
			zero(keys)
			continue
		}
		fresh := make([]keystore.KeyValue, 0, 3)
		for i, typ := range setTypes {
			o := old[i+1]
			v := make([]byte, o.Length)
			if _, err := rand.Read(v); err != nil {
				return 0, err
			}
			fresh = append(fresh, keystore.KeyValue{KVN: byte(p.ToKVN), KID: byte(i + 1), Type: typ, Algorithm: o.Algorithm,
				Value: v, Status: keystore.StatusPending})
		}
		err = r.keys.PutKeys(ctx, tx, c.ID, "key-rotation", fresh)
		zero(fresh)
		if err != nil {
			return 0, err
		}
	}
	return len(cards), nil
}

// CardError is a target card that cannot take part in a key rotation.
type CardError struct {
	ICCID, Problem string
}

func (e *CardError) Error() string { return "Card " + e.ICCID + " " + e.Problem + "." }
