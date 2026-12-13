package keystore

import (
	"context"
	"encoding/hex"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Store is the card key store in PostgreSQL (table card_keys). Every key
// value is wrapped by the KeyWrapper with AAD binding it to its row; nothing
// in this package logs a key value or returns one except to the code that
// uses it (secured packets, the TLS PSK, PUT KEY).
type Store struct {
	db        *gorm.DB
	wrap      KeyWrapper
	transport TransportUnwrapper
	pskHooks  []PSKHook
}

// PSKHook runs inside the transaction that changed the SCP81 PSKs of the
// given cards (the SCP81 module rebuilds its identity map there).
type PSKHook func(ctx context.Context, tx *gorm.DB, cardIDs []uuid.UUID) error

// NewStore creates the key store. transport may be nil (no transport keys).
func NewStore(db *gorm.DB, wrap KeyWrapper, transport TransportUnwrapper) *Store {
	return &Store{db: db, wrap: wrap, transport: transport}
}

// OnPSKChanged registers a hook run when PSKs are written through the store.
// Call it at wiring time, before the store is used.
func (s *Store) OnPSKChanged(h PSKHook) { s.pskHooks = append(s.pskHooks, h) }

// MasterKeyID names the master key new keys are wrapped with.
func (s *Store) MasterKeyID() string { return s.wrap.KeyID() }

// Backend says where the master key lives: "software" (OTA_KEYSTORE_MASTER_KEY
// in the engine's memory) or the name of a hardware module.
func (s *Store) Backend() string {
	if b, ok := s.wrap.(interface{ Backend() string }); ok {
		return b.Backend()
	}
	return "software"
}

// DB returns the store's database handle.
func (s *Store) DB() *gorm.DB { return s.db }

// KeyValue is one key in clear, to write or as read for use. The caller
// zeroizes Value when done.
type KeyValue struct {
	KVN       byte
	KID       byte
	Type      string
	Algorithm string // optional when the type has one algorithm
	Value     []byte
	Status    string // default active
}

// keyRow is a card_keys row.
type keyRow struct {
	CardID     uuid.UUID  `gorm:"column:card_id"`
	KVN        int        `gorm:"column:kvn"`
	KID        int        `gorm:"column:kid"`
	KeyType    string     `gorm:"column:key_type"`
	Usage      string     `gorm:"column:usage"`
	Algorithm  string     `gorm:"column:algorithm"`
	KeyLength  int        `gorm:"column:key_length"`
	WrappedKey []byte     `gorm:"column:wrapped_key"`
	WrapKeyID  string     `gorm:"column:wrap_key_id"`
	KCV        []byte     `gorm:"column:kcv"`
	KCVMethod  string     `gorm:"column:kcv_method"`
	KCVSource  string     `gorm:"column:kcv_source"`
	Status     string     `gorm:"column:status"`
	BatchID    *uuid.UUID `gorm:"column:import_batch_id"`
	SourceFile *string    `gorm:"column:source_file"`
	SourceLine *int       `gorm:"column:source_line"`
	UpdatedAt  time.Time  `gorm:"column:updated_at"`
}

const keyColumns = "card_id, kvn, kid, key_type, usage, algorithm, key_length, wrapped_key, wrap_key_id, kcv, kcv_method, kcv_source, status, import_batch_id, source_file, source_line"

// sealRow validates a clear key and builds its row (wrapped value, KCV).
func (s *Store) sealRow(cardID uuid.UUID, kvn, kid int, typ, usage, alg string, value, kcv []byte, kcvMethod, status string) (*keyRow, error) {
	if kvn < 1 || kvn > 127 {
		return nil, fmt.Errorf("KVN must be 1-127, got %d", kvn)
	}
	if kid < 1 || kid > 127 {
		return nil, fmt.Errorf("KID must be 1-127, got %d", kid)
	}
	if err := checkKeyShape(typ, &usage, &alg, len(value)); err != nil {
		return nil, err
	}
	switch status {
	case "":
		status = StatusActive
	case StatusActive, StatusPending, StatusRetired:
	default:
		return nil, fmt.Errorf("status must be active, pending or retired")
	}
	kcvValue, method, source, err := checkKCV(alg, kcvMethod, kcv, value)
	if err != nil {
		return nil, err
	}
	wrapped, err := s.wrap.Wrap(value, aad(cardID, byte(kvn), byte(kid), typ))
	if err != nil {
		return nil, fmt.Errorf("wrap: %w", err)
	}
	return &keyRow{CardID: cardID, KVN: kvn, KID: kid, KeyType: typ, Usage: usage, Algorithm: alg, KeyLength: len(value),
		WrappedKey: wrapped, WrapKeyID: s.wrap.KeyID(), KCV: kcvValue, KCVMethod: method, KCVSource: source, Status: status}, nil
}

func (s *Store) unwrapRow(r *keyRow) ([]byte, error) {
	v, err := s.wrap.Unwrap(r.WrapKeyID, r.WrappedKey, aad(r.CardID, byte(r.KVN), byte(r.KID), r.KeyType))
	if err != nil {
		return nil, fmt.Errorf("keystore: key %s/kvn%02x/kid%02x: %w", r.CardID, r.KVN, r.KID, err)
	}
	return v, nil
}

// writeRows inserts rows in statements of up to 1000; upsert replaces
// existing (card, KVN, KID) rows.
func writeRows(ctx context.Context, tx *gorm.DB, rows []*keyRow, upsert bool) error {
	const chunk = 1000
	for i := 0; i < len(rows); i += chunk {
		part := rows[i:min(i+chunk, len(rows))]
		var sb strings.Builder
		sb.WriteString("INSERT INTO card_keys (" + keyColumns + ") VALUES ")
		args := make([]any, 0, len(part)*16)
		for j, r := range part {
			if j > 0 {
				sb.WriteByte(',')
			}
			sb.WriteString("(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)")
			args = append(args, r.CardID.String(), r.KVN, r.KID, r.KeyType, r.Usage, r.Algorithm, r.KeyLength, r.WrappedKey,
				r.WrapKeyID, r.KCV, r.KCVMethod, r.KCVSource, r.Status, r.BatchID, r.SourceFile, r.SourceLine)
		}
		if upsert {
			sb.WriteString(` ON CONFLICT (card_id, kvn, kid) DO UPDATE SET key_type = EXCLUDED.key_type, usage = EXCLUDED.usage,
				algorithm = EXCLUDED.algorithm, key_length = EXCLUDED.key_length, wrapped_key = EXCLUDED.wrapped_key,
				wrap_key_id = EXCLUDED.wrap_key_id, kcv = EXCLUDED.kcv, kcv_method = EXCLUDED.kcv_method,
				kcv_source = EXCLUDED.kcv_source, status = EXCLUDED.status, import_batch_id = EXCLUDED.import_batch_id,
				source_file = EXCLUDED.source_file, source_line = EXCLUDED.source_line, updated_at = now()`)
		}
		if err := tx.WithContext(ctx).Exec(sb.String(), args...).Error; err != nil {
			return fmt.Errorf("keystore: write keys: %w", err)
		}
	}
	return nil
}

// PutKeys writes (inserts or replaces) clear keys of one card inside tx;
// KCVs are computed. source labels where they came from (e.g. "api:cards").
func (s *Store) PutKeys(ctx context.Context, tx *gorm.DB, cardID uuid.UUID, source string, keys []KeyValue) error {
	rows := make([]*keyRow, 0, len(keys))
	psk := false
	for _, k := range keys {
		r, err := s.sealRow(cardID, int(k.KVN), int(k.KID), k.Type, "", k.Algorithm, k.Value, nil, "", k.Status)
		if err != nil {
			return fmt.Errorf("keystore: key %02X/%02X: %w", k.KVN, k.KID, err)
		}
		src := source
		r.SourceFile = &src
		rows = append(rows, r)
		psk = psk || k.Type == TypePSK
	}
	if err := writeRows(ctx, tx, rows, true); err != nil {
		return err
	}
	if psk {
		return s.runPSKHooks(ctx, tx, []uuid.UUID{cardID})
	}
	return nil
}

func (s *Store) runPSKHooks(ctx context.Context, tx *gorm.DB, ids []uuid.UUID) error {
	for _, h := range s.pskHooks {
		if err := h(ctx, tx, ids); err != nil {
			return err
		}
	}
	return nil
}

// DeleteKeys removes a card's keys of the given types (all types if none),
// inside tx.
func (s *Store) DeleteKeys(ctx context.Context, tx *gorm.DB, cardID uuid.UUID, types ...string) error {
	q := "DELETE FROM card_keys WHERE card_id = ?"
	args := []any{cardID.String()}
	if len(types) > 0 {
		q += " AND key_type IN ?"
		args = append(args, types)
	}
	return tx.WithContext(ctx).Exec(q, args...).Error
}

// KeyInfo describes a stored key, never its value.
type KeyInfo struct {
	KVN           int       `json:"kvn"`
	KID           int       `json:"kid"`
	Type          string    `json:"type"`
	Usage         string    `json:"usage"`
	Algorithm     string    `json:"algorithm"`
	Length        int       `json:"length"`
	KCV           string    `json:"kcv"`
	KCVMethod     string    `json:"kcv_method"`
	KCVSource     string    `json:"kcv_source"`
	Status        string    `json:"status"`
	ImportBatchID *string   `json:"import_batch_id"`
	SourceFile    *string   `json:"source_file"`
	SourceLine    *int      `json:"source_line"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// Infos lists a card's keys (metadata and KCVs).
func (s *Store) Infos(ctx context.Context, db *gorm.DB, cardID uuid.UUID) ([]KeyInfo, error) {
	if db == nil {
		db = s.db
	}
	var rows []keyRow
	if err := db.WithContext(ctx).Raw(`SELECT `+keyColumns+`, updated_at FROM card_keys WHERE card_id = ? ORDER BY kvn, kid`,
		cardID.String()).Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]KeyInfo, len(rows))
	for i, r := range rows {
		ki := KeyInfo{KVN: r.KVN, KID: r.KID, Type: r.KeyType, Usage: r.Usage, Algorithm: r.Algorithm, Length: r.KeyLength,
			KCV: hex.EncodeToString(r.KCV), KCVMethod: r.KCVMethod, KCVSource: r.KCVSource, Status: r.Status,
			SourceFile: r.SourceFile, SourceLine: r.SourceLine, UpdatedAt: r.UpdatedAt}
		if r.BatchID != nil {
			id := r.BatchID.String()
			ki.ImportBatchID = &id
		}
		out[i] = ki
	}
	return out, nil
}

// Values returns a card's clear keys matching the filter, for building
// commands (PUT KEY). Zero kvn means any; empty statuses and types mean any.
func (s *Store) Values(ctx context.Context, db *gorm.DB, cardID uuid.UUID, kvn byte, statuses []string, types []string) ([]KeyValue, error) {
	if db == nil {
		db = s.db
	}
	q := db.WithContext(ctx).Table("card_keys").Select(keyColumns).Where("card_id = ?", cardID.String())
	if kvn != 0 {
		q = q.Where("kvn = ?", int(kvn))
	}
	if len(statuses) > 0 {
		q = q.Where("status IN ?", statuses)
	}
	if len(types) > 0 {
		q = q.Where("key_type IN ?", types)
	}
	var rows []keyRow
	if err := q.Order("kvn, kid").Find(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]KeyValue, 0, len(rows))
	for i := range rows {
		v, err := s.unwrapRow(&rows[i])
		if err != nil {
			for _, k := range out {
				clear(k.Value)
			}
			return nil, err
		}
		out = append(out, KeyValue{KVN: byte(rows[i].KVN), KID: byte(rows[i].KID), Type: rows[i].KeyType,
			Algorithm: rows[i].Algorithm, Value: v, Status: rows[i].Status})
	}
	return out, nil
}

// Value returns one clear key if its type is one of types and its status
// active or pending. The caller zeroizes it.
func (s *Store) Value(ctx context.Context, ref KeyRef, types ...string) ([]byte, error) {
	var rows []keyRow
	if err := s.db.WithContext(ctx).Table("card_keys").Select(keyColumns).
		Where("card_id = ? AND kvn = ? AND kid = ? AND key_type IN ? AND status IN ?",
			ref.CardID, int(ref.KVN), int(ref.KID), types, []string{StatusActive, StatusPending}).
		Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("keystore: load %s: %w", ref, err)
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("keystore: no key %s", ref)
	}
	return s.unwrapRow(&rows[0])
}

// SetStatus changes the status of a card's key set inside tx and returns
// the number of keys changed. fromStatus "" matches any.
func (s *Store) SetStatus(ctx context.Context, tx *gorm.DB, cardID uuid.UUID, kvn byte, fromStatus, toStatus string) (int64, error) {
	q := tx.WithContext(ctx).Table("card_keys").Where("card_id = ? AND kvn = ?", cardID.String(), int(kvn))
	if fromStatus != "" {
		q = q.Where("status = ?", fromStatus)
	}
	res := q.Updates(map[string]any{"status": toStatus, "updated_at": gorm.Expr("now()")})
	return res.RowsAffected, res.Error
}
