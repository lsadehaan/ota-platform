package keystore

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"

	"github.com/google/uuid"
	"go.uber.org/zap"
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

// ErrUnknownIdentity is returned for a PSK identity that maps to no usable
// key: the TLS handshake must be aborted.
var ErrUnknownIdentity = errors.New("keystore: unknown PSK identity")

// PSKProvider is the SCP81 key hook: it resolves a PSK identity to a card
// key and releases the DEK needed to cipher keys in PUT KEY. Implementations
// never log key values.
type PSKProvider interface {
	// ResolvePSK looks up the identity the card sent in ClientKeyExchange.
	// lookupKey is the form it is indexed under (exact bytes, or the decoded
	// TLVs of an SGP.02 hex identity); identity is the raw value, which a
	// derived-PSK card's method receives.
	ResolvePSK(ctx context.Context, lookupKey, identity []byte) (*PSKMatch, error)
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

// PSK sources of a card (scp81_cards.psk_source).
const (
	PSKStored  = "stored"  // the PSK is a card_keys row (scp81_psk)
	PSKDerived = "derived" // the card's derivation method computes it from a master key and the identity
)

// DeriveRequest is what a PSKDeriver gets: the active version of the card's
// method, the master keys the card may use, the exact identity bytes the card
// sent, the card and the key (KVN/KID) the identity maps to.
type DeriveRequest struct {
	MethodID   uuid.UUID
	Version    int
	MasterKeys []string
	Identity   []byte
	Card       DeriveCard
	Ref        KeyRef
}

// DeriveCard identifies the card for a derivation.
type DeriveCard struct {
	ICCID string
	IMSI  string
	EID   string
}

// PSKDeriver computes a card's TLS PSK instead of storing it, for card
// populations whose PSKs an operator derives from a master key
// (internal/derive runs the method, a script). It returns the PSK (16 to 64
// bytes); the caller zeroizes it.
type PSKDeriver interface {
	DerivePSK(ctx context.Context, req DeriveRequest) ([]byte, error)
}

var (
	pskMu        sync.RWMutex
	pskFactories = map[string]PSKFactory{}
)

// PSKFactory builds a PSKProvider for a backend.
type PSKFactory func(cfg Config, store *Store, deriver PSKDeriver, logger *zap.Logger) (PSKProvider, error)

// RegisterPSK registers a named PSK backend (HSM packages call it from init).
func RegisterPSK(name string, f PSKFactory) {
	pskMu.Lock()
	defer pskMu.Unlock()
	pskFactories[name] = f
}

// BuildPSK returns the PSK provider of the configured backend; "software"
// (the default) reads card_keys through store.
func BuildPSK(cfg Config, store *Store, deriver PSKDeriver, logger *zap.Logger) (PSKProvider, error) {
	if cfg.Backend == "" || cfg.Backend == "software" {
		return NewSoftwarePSKStore(store, deriver, logger), nil
	}
	pskMu.RLock()
	f, ok := pskFactories[cfg.Backend]
	pskMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("keystore: no PSK backend %q", cfg.Backend)
	}
	return f(cfg, store, deriver, logger)
}

// SoftwarePSKStore resolves identities from PostgreSQL: stored PSKs are
// unwrapped from card_keys, derived ones computed by the deriver.
type SoftwarePSKStore struct {
	store   *Store
	deriver PSKDeriver
	logger  *zap.Logger
}

// NewSoftwarePSKStore creates the software PSK provider.
func NewSoftwarePSKStore(store *Store, deriver PSKDeriver, logger *zap.Logger) *SoftwarePSKStore {
	return &SoftwarePSKStore{store: store, deriver: deriver, logger: logger}
}

// ResolvePSK implements PSKProvider. A stored key must be a scp81_psk with
// status active or pending; the card must be active.
func (s *SoftwarePSKStore) ResolvePSK(ctx context.Context, lookupKey, identity []byte) (*PSKMatch, error) {
	var row struct {
		CardID     uuid.UUID  `gorm:"column:card_id"`
		KVN        int        `gorm:"column:kvn"`
		KID        int        `gorm:"column:kid"`
		Source     string     `gorm:"column:psk_source"`
		MethodID   *uuid.UUID `gorm:"column:psk_method_id"`
		Version    *int       `gorm:"column:active_version"`
		MasterKeys string     `gorm:"column:master_keys"`
		ICCID      string     `gorm:"column:iccid"`
		IMSI       string     `gorm:"column:imsi"`
		EID        *string    `gorm:"column:eid"`
	}
	res := s.store.db.WithContext(ctx).Raw(`
		SELECT i.card_id, i.kvn, i.kid, sc.psk_source, sc.psk_method_id, m.active_version,
		       COALESCE(array_to_string(sc.psk_master_keys, ','), '') AS master_keys, c.iccid, c.imsi, sc.eid
		FROM scp81_identities i
		JOIN scp81_cards sc ON sc.card_id = i.card_id
		JOIN cards c ON c.id = i.card_id
		LEFT JOIN derivation_methods m ON m.id = sc.psk_method_id
		WHERE i.lookup_key = ? AND c.status = 'active'`, lookupKey).Scan(&row)
	if res.Error != nil {
		return nil, fmt.Errorf("keystore: resolve PSK identity: %w", res.Error)
	}
	if res.RowsAffected == 0 {
		return nil, ErrUnknownIdentity
	}
	ref := KeyRef{CardID: row.CardID.String(), KVN: byte(row.KVN), KID: byte(row.KID)}
	if row.Source != PSKDerived {
		psk, err := s.store.Value(ctx, ref, TypePSK)
		if err != nil {
			s.logger.Warn("scp81: identity without a usable stored PSK", zap.String("key", ref.String()), zap.Error(err))
			return nil, ErrUnknownIdentity
		}
		return &PSKMatch{Ref: ref, PSK: psk}, nil
	}
	if row.MethodID == nil || row.Version == nil || row.MasterKeys == "" {
		return nil, fmt.Errorf("keystore: card %s derives its PSK but has no active method or no master key", ref.CardID)
	}
	if s.deriver == nil {
		return nil, fmt.Errorf("keystore: card %s derives its PSK but this engine has no deriver", ref.CardID)
	}
	// A label has no comma.
	req := DeriveRequest{MethodID: *row.MethodID, Version: *row.Version, MasterKeys: strings.Split(row.MasterKeys, ","),
		Identity: append([]byte(nil), identity...), Ref: ref, Card: DeriveCard{ICCID: row.ICCID, IMSI: row.IMSI}}
	if row.EID != nil {
		req.Card.EID = *row.EID
	}
	psk, err := s.deriver.DerivePSK(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("keystore: derive PSK %s: %w", ref, err)
	}
	if len(psk) < 16 || len(psk) > 64 {
		clear(psk)
		return nil, fmt.Errorf("keystore: derive PSK %s: a PSK has 16 to 64 bytes, not %d", ref, len(psk))
	}
	return &PSKMatch{Ref: ref, PSK: psk}, nil
}

// DEK implements PSKProvider.
func (s *SoftwarePSKStore) DEK(ctx context.Context, ref KeyRef) ([]byte, error) {
	return s.store.Value(ctx, ref, TypeDEK)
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
