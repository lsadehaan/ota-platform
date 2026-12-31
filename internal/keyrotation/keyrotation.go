// Package keyrotation changes the SCP80 key set of cards over SMS: a
// key_rotation campaign sends each card a PUT KEY (GlobalPlatform 11.8) that
// replaces the card's own key set (cards.kvn) with its pending key set ToKVN
// (KIc, KID, KIK at key identifiers 1, 2, 3). The key values are ciphered
// with the KIK of the card's current set, which also secures the command.
// When the card's answer carries the new key version and the check value of
// every key, the pending set becomes active, the old one retired and the card
// uses the new set from then on.
//
// When the outcome is unknown (no answer, or one that does not confirm the
// keys) nothing changes until a check: the engine sends the card a harmless
// command secured with the new set, then, if that fails, with the current
// one. Activate, KeepCurrent and NeedsAttention record what the check found;
// a key_check campaign runs the same check on its own.
//
// Key values are only read here to build commands and to compute check
// values; they are never logged or returned outside the engine.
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

// CheckType is the campaign type and template ID of a key check.
const CheckType = "key_check"

// MaxKVN is the highest SCP80 key set: the KIc and KID bytes of a secured
// packet name the set in 4 bits (TS 102 225 5.1.2).
const MaxKVN = 15

// Key states of a card (cards.key_state).
const (
	StateNotApplied     = "rotation_not_applied"
	StateNeedsAttention = "needs_attention"
)

// Where the new keys come from.
const (
	KeysGenerated = "generated" // made by the engine when the campaign was created
	KeysImported  = "imported"  // imported as a pending key set (key imports)
)

// Params are a key rotation's template parameters. Each card's current set
// is its own (cards.kvn).
type Params struct {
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
	if p.ToKVN < 1 || p.ToKVN > MaxKVN {
		return fmt.Errorf("to_kvn is the new key set, 1–%d", MaxKVN)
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
	return fmt.Sprintf("PUT KEY: new key set %02X (%s)", p.ToKVN, how)
}

// setTypes are the key types of an SCP80 key set, by key identifier 1, 2, 3.
var setTypes = []string{keystore.TypeKIc, keystore.TypeKID, keystore.TypeKIK}

// Rotator builds the PUT KEY of a card and records the card's answer.
type Rotator struct {
	keys  *keystore.Store
	db    *gorm.DB
	fence Fence
}

// Fence fails when the engine does not own the card, and keeps it the owner
// until the transaction ends (pgstore.Owner.Fence).
type Fence func(tx *gorm.DB, cardID string) error

// New returns a Rotator over the key store. fence is needed to record answers.
func New(keys *keystore.Store, db *gorm.DB, fence Fence) *Rotator {
	return &Rotator{keys: keys, db: db, fence: fence}
}

// fenced runs a change of a card's keys in a transaction. An engine that lost
// the card must not make one: its new owner may have decided otherwise.
func (r *Rotator) fenced(ctx context.Context, cardID string, change func(tx *gorm.DB) error) error {
	return r.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := r.fence(tx, cardID); err != nil {
			return err
		}
		return change(tx)
	})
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
	return r.keySet(ctx, tx, cardID, kvn, keystore.StatusPending)
}

// keySet is pendingSet for a set with this status.
func (r *Rotator) keySet(ctx context.Context, tx *gorm.DB, cardID uuid.UUID, kvn byte, status string) ([]keystore.KeyValue, error) {
	keys, err := r.keys.Values(ctx, tx, cardID, kvn, []string{status}, setTypes)
	if err != nil {
		return nil, err
	}
	if len(keys) != 3 {
		zero(keys)
		return nil, fmt.Errorf("the card has no complete %s key set %02X (KIc, KID and KIK)", status, kvn)
	}
	for i, k := range keys {
		if int(k.KID) != i+1 || k.Type != setTypes[i] {
			zero(keys)
			return nil, fmt.Errorf("%s key set %02X must hold KIc, KID and KIK at key identifiers 1, 2 and 3", status, kvn)
		}
	}
	return keys, nil
}

// PutKey builds the card's PUT KEY: pending key set toKVN replacing the
// card's set fromKVN, the values ciphered with the KIK of fromKVN (the set
// the command is secured with).
func (r *Rotator) PutKey(ctx context.Context, cardID string, fromKVN, toKVN byte) ([]byte, error) {
	secureKVN := fromKVN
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
// set and, when they match, activates it (see Activate). problem says why the
// answer does not confirm the keys; err is a failure of the engine (nothing
// was changed). The same answer again, after the set was activated, confirms it
// too: an engine that dies after this leaves the answer to the next one.
func (r *Rotator) Confirm(ctx context.Context, cardID string, toKVN byte, responseData []byte) (problem string, err error) {
	id, err := uuid.Parse(cardID)
	if err != nil {
		return "", err
	}
	err = r.fenced(ctx, id.String(), func(tx *gorm.DB) error {
		from, err := lockCard(tx, id)
		if err != nil {
			return err
		}
		status := keystore.StatusPending
		if from == toKVN {
			status = keystore.StatusActive
		}
		keys, err := r.keySet(ctx, tx, id, toKVN, status)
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
		if from == toKVN {
			return nil
		}
		return activate(tx, id, from, toKVN, fmt.Sprintf("the card confirmed its new key set %02X", toKVN))
	})
	return problem, err
}

// lockCard locks the card's row and returns its key set.
func lockCard(tx *gorm.DB, id uuid.UUID) (byte, error) {
	var kvn []int
	if err := tx.Raw(`SELECT kvn FROM cards WHERE id = ? FOR UPDATE`, id).Scan(&kvn).Error; err != nil {
		return 0, err
	}
	if len(kvn) == 0 {
		return 0, fmt.Errorf("no card %s", id)
	}
	return byte(kvn[0]), nil
}

// activate makes the pending set toKVN the card's active set and its key set,
// retires the set it used (from) and clears its key state.
func activate(tx *gorm.DB, id uuid.UUID, from, toKVN byte, why string) error {
	res := tx.Exec(`UPDATE card_keys SET status = 'active', updated_at = now()
		WHERE card_id = ? AND kvn = ? AND status = 'pending' AND kid IN (1, 2, 3)`, id, int(toKVN))
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected != 3 {
		return fmt.Errorf("activating key set %02X changed %d keys, not 3", toKVN, res.RowsAffected)
	}
	if from != toKVN {
		if err := tx.Exec(`UPDATE card_keys SET status = 'retired', updated_at = now()
			WHERE card_id = ? AND kvn = ? AND status = 'active' AND key_type IN ('scp80_kic', 'scp80_kid', 'scp80_kik')`,
			id, int(from)).Error; err != nil {
			return err
		}
	}
	if err := tx.Exec(`UPDATE cards SET kvn = ?, key_state = NULL, key_state_at = NULL WHERE id = ?`, int(toKVN), id).Error; err != nil {
		return err
	}
	return audit(tx, "card.keys_activated", id, fmt.Sprintf("Key set %02X → %02X: %s", from, toKVN, why))
}

// audit records a change of the card's keys by the engine (audit_events).
func audit(tx *gorm.DB, action string, id uuid.UUID, summary string) error {
	return tx.Exec(`INSERT INTO audit_events (actor_kind, actor_name, action, object_type, object_id, outcome, summary)
		VALUES ('engine', 'engine', ?, 'card', ?, 'ok', ?)`, action, id.String(), summary).Error
}

// PendingKVN returns the card's key set kvn (with kvn 0 its lowest one) if it
// is pending as a complete SCP80 set: the new keys of a rotation not
// confirmed yet. ok is false when the card has none.
func (r *Rotator) PendingKVN(ctx context.Context, cardID string, kvn byte) (pending byte, ok bool, err error) {
	id, err := uuid.Parse(cardID)
	if err != nil {
		return 0, false, err
	}
	var sets []int
	if err := r.db.WithContext(ctx).Raw(`SELECT kvn FROM card_keys
		WHERE card_id = ? AND status = 'pending' AND kvn BETWEEN 1 AND ? AND (? = 0 OR kvn = ?)
		  AND kid IN (1, 2, 3) AND key_type IN ('scp80_kic', 'scp80_kid', 'scp80_kik')
		GROUP BY kvn HAVING count(*) = 3 ORDER BY kvn LIMIT 1`, id, MaxKVN, int(kvn), int(kvn)).Scan(&sets).Error; err != nil {
		return 0, false, err
	}
	if len(sets) == 0 {
		return 0, false, nil
	}
	return byte(sets[0]), true, nil
}

// ProbeKeys returns the KIc and KID of the card's pending key set kvn, to
// secure a check with the new keys. The caller zeroizes them.
func (r *Rotator) ProbeKeys(ctx context.Context, cardID string, kvn byte) (kic, kid []byte, err error) {
	id, err := uuid.Parse(cardID)
	if err != nil {
		return nil, nil, err
	}
	keys, err := r.pendingSet(ctx, r.db, id, kvn)
	if err != nil {
		return nil, nil, err
	}
	clear(keys[2].Value) // the KIK is not needed
	return keys[0].Value, keys[1].Value, nil
}

// Activate makes the card's pending set kvn its key set after a check with
// those keys worked.
func (r *Rotator) Activate(ctx context.Context, cardID string, kvn byte, why string) error {
	id, err := uuid.Parse(cardID)
	if err != nil {
		return err
	}
	return r.fenced(ctx, id.String(), func(tx *gorm.DB) error {
		from, err := lockCard(tx, id)
		if err != nil {
			return err
		}
		if from == kvn {
			return nil // already active
		}
		return activate(tx, id, from, kvn, why)
	})
}

// KeepCurrent records that a check with the card's current keys worked. With
// a pending set the card did not take the new keys: its key state becomes
// rotation_not_applied (the pending keys stay for another rotation with
// new_keys imported). Without one the key state is cleared.
func (r *Rotator) KeepCurrent(ctx context.Context, cardID string, pending bool, why string) error {
	id, err := uuid.Parse(cardID)
	if err != nil {
		return err
	}
	return r.fenced(ctx, id.String(), func(tx *gorm.DB) error {
		if !pending {
			res := tx.Exec(`UPDATE cards SET key_state = NULL, key_state_at = NULL WHERE id = ? AND key_state IS NOT NULL`, id)
			if res.Error != nil || res.RowsAffected == 0 {
				return res.Error
			}
			return audit(tx, "card.keys_checked", id, "The card's current keys work: "+why)
		}
		if err := tx.Exec(`UPDATE cards SET key_state = ?, key_state_at = now() WHERE id = ?`, StateNotApplied, id).Error; err != nil {
			return err
		}
		return audit(tx, "card.keys_not_applied", id, "Rotation not applied: "+why)
	})
}

// NeedsAttention records that the card answered neither with its current
// keys nor with new ones. Its keys stay as they are.
func (r *Rotator) NeedsAttention(ctx context.Context, cardID, why string) error {
	id, err := uuid.Parse(cardID)
	if err != nil {
		return err
	}
	return r.fenced(ctx, id.String(), func(tx *gorm.DB) error {
		if err := tx.Exec(`UPDATE cards SET key_state = ?, key_state_at = now() WHERE id = ?`, StateNeedsAttention, id).Error; err != nil {
			return err
		}
		return audit(tx, "card.keys_need_attention", id, "Needs attention: "+why)
	})
}

func hexOrNothing(b []byte) string {
	if len(b) == 0 {
		return "no data"
	}
	return hex.EncodeToString(b)
}

// Prepare readies the target cards of a key rotation campaign inside tx:
// every card needs an active SCP80 key set at its own KVN with its KIK, and
// no active keys at p.ToKVN. With generated keys the engine makes a new pending
// set p.ToKVN for each card (same algorithms and lengths as the old set);
// with imported keys each card must already have one. Retired keys at
// p.ToKVN are replaced. It returns the number
// of cards.
func (r *Rotator) Prepare(ctx context.Context, tx *gorm.DB, campaignID uuid.UUID, p Params) (int, error) {
	type cardRow struct {
		ID    uuid.UUID `gorm:"column:id"`
		ICCID string    `gorm:"column:iccid"`
		KVN   int       `gorm:"column:kvn"`
	}
	var cards []cardRow
	if err := tx.WithContext(ctx).Raw(`SELECT c.id, c.iccid, c.kvn FROM campaign_targets t JOIN cards c ON c.id = t.card_id
		WHERE t.campaign_id = ? ORDER BY c.iccid`, campaignID).Scan(&cards).Error; err != nil {
		return 0, err
	}
	for _, c := range cards {
		if c.KVN == p.ToKVN {
			return 0, &CardError{ICCID: c.ICCID, Problem: fmt.Sprintf("already uses key set %02X", p.ToKVN)}
		}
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
			if k.KVN == c.KVN && k.Status == keystore.StatusActive {
				old[k.KID] = k
			}
		}
		for i, typ := range setTypes {
			if k, ok := old[i+1]; !ok || k.Type != typ {
				return 0, &CardError{ICCID: c.ICCID, Problem: fmt.Sprintf("has no active %s at key identifier %d of its key set %02X", typ, i+1, c.KVN)}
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
