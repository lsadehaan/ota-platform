package keystore

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"go.uber.org/zap"
	"gorm.io/gorm"
)

// KeyRef names one Security Domain key of a card: key version number and
// key identifier (GPCS 11.1.8). It is safe to log.
type KeyRef struct {
	CardID string
	KVN    byte
	KID    byte
}

func (r KeyRef) String() string { return fmt.Sprintf("%s/kvn%02x/kid%02x", r.CardID, r.KVN, r.KID) }

// PSKMatch is the result of resolving a TLS PSK identity.
type PSKMatch struct {
	Ref KeyRef
	// PSK is the clear key for the TLS terminator. The caller zeroizes it
	// once handed over.
	PSK []byte
}

// ErrUnknownIdentity is returned for a PSK identity that maps to no active
// or pending key: the TLS handshake must be aborted.
var ErrUnknownIdentity = errors.New("keystore: unknown PSK identity")

// PSKProvider is the SCP81 key hook: it resolves a PSK identity to a card
// key and releases the DEK needed to cipher keys in PUT KEY. The software
// implementation reads card_keys; an HSM backend registers its own with
// RegisterPSK. Implementations never log key values.
type PSKProvider interface {
	// ResolvePSK looks up the raw identity from ClientKeyExchange. lookupKey
	// is the normalised key (scp81.LookupKey) the identity is stored under.
	ResolvePSK(ctx context.Context, lookupKey []byte) (*PSKMatch, error)
	// CipherKey ciphers a clear key value under the DEK named by dek, AES-CBC
	// with a zero ICV (GPCS Amendment D / Amendment B 3.8). An HSM backend
	// does this without releasing the DEK.
	CipherKey(ctx context.Context, dek KeyRef, clearKey []byte) ([]byte, error)
	// DEK returns the clear DEK, for software PUT KEY building. HSM backends
	// return ErrKeyNotExportable and the caller uses CipherKey.
	DEK(ctx context.Context, dek KeyRef) ([]byte, error)
}

// ErrKeyNotExportable is returned by backends that keep keys inside an HSM.
var ErrKeyNotExportable = errors.New("keystore: key is not exportable")

// PSKFactory builds a PSKProvider for a backend.
type PSKFactory func(cfg Config, db *gorm.DB, logger *zap.Logger) (PSKProvider, error)

var (
	pskMu        sync.RWMutex
	pskFactories = map[string]PSKFactory{}
)

// RegisterPSK registers a named PSK backend (HSM packages call it from init).
func RegisterPSK(name string, f PSKFactory) {
	pskMu.Lock()
	defer pskMu.Unlock()
	pskFactories[name] = f
}

// BuildPSK returns the PSK provider of the configured backend; "software"
// (the default) reads card_keys.
func BuildPSK(cfg Config, db *gorm.DB, logger *zap.Logger) (PSKProvider, error) {
	if cfg.Backend == "" || cfg.Backend == "software" {
		return NewSoftwarePSKStore(db), nil
	}
	pskMu.RLock()
	f, ok := pskFactories[cfg.Backend]
	pskMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("keystore: no PSK backend %q", cfg.Backend)
	}
	return f(cfg, db, logger)
}

// SoftwarePSKStore resolves identities and keys from PostgreSQL.
type SoftwarePSKStore struct {
	db *gorm.DB
}

// NewSoftwarePSKStore creates the software PSK provider.
func NewSoftwarePSKStore(db *gorm.DB) *SoftwarePSKStore { return &SoftwarePSKStore{db: db} }

// ResolvePSK implements PSKProvider. Only keys of type psk_tls with status
// active or pending (a key set being rotated in) match; a retired key or a
// blocked card does not.
func (s *SoftwarePSKStore) ResolvePSK(ctx context.Context, lookupKey []byte) (*PSKMatch, error) {
	var row struct {
		CardID   string `gorm:"column:card_id"`
		KVN      int    `gorm:"column:kvn"`
		KID      int    `gorm:"column:kid"`
		KeyValue []byte `gorm:"column:key_value"`
	}
	res := s.db.WithContext(ctx).Raw(`
		SELECT i.card_id::text AS card_id, k.kvn, k.kid, k.key_value
		FROM scp81_identities i
		JOIN card_keys k ON k.card_id = i.card_id AND k.kvn = i.kvn AND k.kid = i.kid
		JOIN cards c ON c.id = i.card_id
		WHERE i.lookup_key = ? AND k.key_type = 'psk_tls'
		  AND k.status IN ('active', 'pending') AND c.status = 'active'`, lookupKey).Scan(&row)
	if res.Error != nil {
		return nil, fmt.Errorf("keystore: resolve PSK identity: %w", res.Error)
	}
	if res.RowsAffected == 0 || len(row.KeyValue) == 0 {
		return nil, ErrUnknownIdentity
	}
	return &PSKMatch{Ref: KeyRef{CardID: row.CardID, KVN: byte(row.KVN), KID: byte(row.KID)}, PSK: row.KeyValue}, nil
}

// DEK implements PSKProvider.
func (s *SoftwarePSKStore) DEK(ctx context.Context, ref KeyRef) ([]byte, error) {
	var row struct {
		KeyValue []byte `gorm:"column:key_value"`
	}
	res := s.db.WithContext(ctx).Raw(`
		SELECT key_value FROM card_keys
		WHERE card_id = ? AND kvn = ? AND kid = ? AND key_type = 'aes' AND status IN ('active', 'pending')`,
		ref.CardID, int(ref.KVN), int(ref.KID)).Scan(&row)
	if res.Error != nil {
		return nil, fmt.Errorf("keystore: load DEK %s: %w", ref, res.Error)
	}
	if len(row.KeyValue) == 0 {
		return nil, fmt.Errorf("keystore: no DEK %s", ref)
	}
	return row.KeyValue, nil
}

// CipherKey implements PSKProvider in software.
func (s *SoftwarePSKStore) CipherKey(ctx context.Context, ref KeyRef, clearKey []byte) ([]byte, error) {
	dek, err := s.DEK(ctx, ref)
	if err != nil {
		return nil, err
	}
	defer clear(dek)
	return cbcZeroIV(dek, clearKey)
}
