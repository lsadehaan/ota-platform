package keystore

import (
	"context"
	"errors"
	"fmt"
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
	// derived-PSK card's deriver receives.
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
	PSKDerived = "derived" // a PSKDeriver computes it from a master key and the identity
)

// DeriveRequest is what a PSKDeriver gets: the master key reference set for
// the card, the exact identity bytes the card sent, the card and the key
// (KVN/KID) the identity maps to.
type DeriveRequest struct {
	MasterKeyRef string
	Identity     []byte
	Card         DeriveCard
	Ref          KeyRef
}

// DeriveCard identifies the card for a derivation.
type DeriveCard struct {
	ID    string
	ICCID string
	IMSI  string
	EID   string
}

// PSKDeriver computes a card's TLS PSK instead of storing it, for card
// populations whose PSKs an operator derives from a master key. Only the
// interface lives here: each derivation method is a backend that registers
// itself with RegisterDeriver (typically next to the HSM holding the master
// key). It returns the PSK (16 to 64 bytes); the caller zeroizes it.
type PSKDeriver interface {
	DerivePSK(ctx context.Context, req DeriveRequest) ([]byte, error)
}

// DeriverFactory builds a named PSKDeriver.
type DeriverFactory func(cfg Config, logger *zap.Logger) (PSKDeriver, error)

var (
	pskMu            sync.RWMutex
	pskFactories     = map[string]PSKFactory{}
	deriverFactories = map[string]DeriverFactory{}
)

// RegisterDeriver registers a PSK derivation backend under the name cards
// refer to (scp81_cards.psk_deriver).
func RegisterDeriver(name string, f DeriverFactory) {
	pskMu.Lock()
	defer pskMu.Unlock()
	deriverFactories[name] = f
}

// Derivers lists the registered derivation backends.
func Derivers() []string {
	pskMu.RLock()
	defer pskMu.RUnlock()
	out := make([]string, 0, len(deriverFactories))
	for n := range deriverFactories {
		out = append(out, n)
	}
	return out
}

// PSKFactory builds a PSKProvider for a backend.
type PSKFactory func(cfg Config, store *Store, logger *zap.Logger) (PSKProvider, error)

// RegisterPSK registers a named PSK backend (HSM packages call it from init).
func RegisterPSK(name string, f PSKFactory) {
	pskMu.Lock()
	defer pskMu.Unlock()
	pskFactories[name] = f
}

// BuildPSK returns the PSK provider of the configured backend; "software"
// (the default) reads card_keys through store.
func BuildPSK(cfg Config, store *Store, logger *zap.Logger) (PSKProvider, error) {
	if cfg.Backend == "" || cfg.Backend == "software" {
		return NewSoftwarePSKStore(cfg, store, logger), nil
	}
	pskMu.RLock()
	f, ok := pskFactories[cfg.Backend]
	pskMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("keystore: no PSK backend %q", cfg.Backend)
	}
	return f(cfg, store, logger)
}

// SoftwarePSKStore resolves identities from PostgreSQL: stored PSKs are
// unwrapped from card_keys, derived ones computed by the card's deriver.
type SoftwarePSKStore struct {
	cfg    Config
	store  *Store
	logger *zap.Logger

	mu       sync.Mutex
	derivers map[string]PSKDeriver
}

// NewSoftwarePSKStore creates the software PSK provider.
func NewSoftwarePSKStore(cfg Config, store *Store, logger *zap.Logger) *SoftwarePSKStore {
	return &SoftwarePSKStore{cfg: cfg, store: store, logger: logger, derivers: map[string]PSKDeriver{}}
}

func (s *SoftwarePSKStore) deriver(name string) (PSKDeriver, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if d, ok := s.derivers[name]; ok {
		return d, nil
	}
	pskMu.RLock()
	f, ok := deriverFactories[name]
	pskMu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("keystore: no PSK deriver %q is registered", name)
	}
	d, err := f(s.cfg, s.logger)
	if err != nil {
		return nil, err
	}
	s.derivers[name] = d
	return d, nil
}

// ResolvePSK implements PSKProvider. A stored key must be a scp81_psk with
// status active or pending; the card must be active.
func (s *SoftwarePSKStore) ResolvePSK(ctx context.Context, lookupKey, identity []byte) (*PSKMatch, error) {
	var row struct {
		CardID       uuid.UUID `gorm:"column:card_id"`
		KVN          int       `gorm:"column:kvn"`
		KID          int       `gorm:"column:kid"`
		Source       string    `gorm:"column:psk_source"`
		Deriver      *string   `gorm:"column:psk_deriver"`
		MasterKeyRef *string   `gorm:"column:psk_master_key_ref"`
		ICCID        string    `gorm:"column:iccid"`
		IMSI         string    `gorm:"column:imsi"`
		EID          *string   `gorm:"column:eid"`
	}
	res := s.store.db.WithContext(ctx).Raw(`
		SELECT i.card_id, i.kvn, i.kid, sc.psk_source, sc.psk_deriver, sc.psk_master_key_ref, c.iccid, c.imsi, sc.eid
		FROM scp81_identities i
		JOIN scp81_cards sc ON sc.card_id = i.card_id
		JOIN cards c ON c.id = i.card_id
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
	if row.Deriver == nil || row.MasterKeyRef == nil {
		return nil, fmt.Errorf("keystore: card %s derives its PSK but has no deriver or master key reference", ref.CardID)
	}
	d, err := s.deriver(*row.Deriver)
	if err != nil {
		return nil, err
	}
	req := DeriveRequest{MasterKeyRef: *row.MasterKeyRef, Identity: append([]byte(nil), identity...), Ref: ref,
		Card: DeriveCard{ID: ref.CardID, ICCID: row.ICCID, IMSI: row.IMSI}}
	if row.EID != nil {
		req.Card.EID = *row.EID
	}
	psk, err := d.DerivePSK(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("keystore: derive PSK %s: %w", ref, err)
	}
	if len(psk) < 16 || len(psk) > 64 {
		clear(psk)
		return nil, fmt.Errorf("keystore: deriver %q returned a %d-byte PSK", *row.Deriver, len(psk))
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
