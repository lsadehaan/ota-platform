package derive

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"golang.org/x/sync/singleflight"
	"gorm.io/gorm"

	"ota-platform/internal/keystore"
)

// ProviderSoftware is the provider of master keys kept in the key store.
const ProviderSoftware = "software"

// EnvHSM names the HSM provider of master keys ("pkcs11"); empty: none.
const EnvHSM = "OTA_MASTER_KEY_HSM"

// Provider keeps master keys outside the engine, in an HSM.
type Provider interface {
	Name() string
	// Open gives the key a master key stands for. An operation with it fails if
	// the HSM has no such key, has it under this name twice, would give it
	// out, or if it is not a key of the algorithm.
	Open(ctx context.Context, ref KeyRef) (MasterKey, error)
	Close() error
}

// KeyRef names a key in an HSM.
type KeyRef struct {
	Label     string // its name there
	Algorithm string
	// ID tells master keys apart, for the provider to remember what it has
	// checked.
	ID string
	// Check compares the check value. The provider calls it with each object it
	// finds under the name before the object is used for anything else, as
	// another key may have taken the name. nil: no check.
	Check func(ctx context.Context, k MasterKey) error
}

// ErrRetry is returned by a key of a provider that lost its connection or the
// key: the operation can be tried once more.
var ErrRetry = errors.New("the connection to the key was lost")

// ProviderFactory builds a provider from its environment variables.
type ProviderFactory func(logger *zap.Logger) (Provider, error)

var providers = map[string]ProviderFactory{}

// RegisterProvider makes a provider known; packages call it from init.
func RegisterProvider(name string, f ProviderFactory) { providers[name] = f }

// ProviderFromEnv builds the HSM provider OTA_MASTER_KEY_HSM names, nil if none.
func ProviderFromEnv(logger *zap.Logger) (Provider, error) {
	name := os.Getenv(EnvHSM)
	if name == "" {
		return nil, nil
	}
	f, ok := providers[name]
	if !ok {
		return nil, fmt.Errorf("derive: %s=%s, but this engine was built without that provider", EnvHSM, name)
	}
	return f(logger)
}

// Problem is a request the caller can correct.
type Problem struct {
	Kind ProblemKind
	Msg  string
}

// ProblemKind says what is wrong with a request.
type ProblemKind int

// Kinds.
const (
	Invalid ProblemKind = iota
	Conflict
	NotFound
)

func (p *Problem) Error() string { return p.Msg }

func invalid(format string, args ...any) error {
	return &Problem{Invalid, fmt.Sprintf(format, args...)}
}

func conflict(format string, args ...any) error {
	return &Problem{Conflict, fmt.Sprintf(format, args...)}
}

// Service holds methods and master keys in the database and derives PSKs
// (keystore.PSKDeriver). Engines on one database need nothing else in common:
// the active version comes with every lookup, a master key is read when it
// is used, and only compiled versions, which never change, are kept.
type Service struct {
	db     *gorm.DB
	keys   *keystore.Store
	hsm    Provider
	logger *zap.Logger

	flight singleflight.Group
	mu     sync.Mutex
	progs  map[versionRef]*Program
}

type versionRef struct {
	method  uuid.UUID
	version int
}

// maxPrograms bounds the compiled versions kept.
const maxPrograms = 64

// NewService creates the service. hsm may be nil.
func NewService(db *gorm.DB, keys *keystore.Store, hsm Provider, logger *zap.Logger) *Service {
	return &Service{db: db, keys: keys, hsm: hsm, logger: logger, progs: map[versionRef]*Program{}}
}

// HSM names the HSM provider of this engine, "" if it has none.
func (s *Service) HSM() string {
	if s.hsm == nil {
		return ""
	}
	return s.hsm.Name()
}

// DerivePSK implements keystore.PSKDeriver.
func (s *Service) DerivePSK(ctx context.Context, req keystore.DeriveRequest) ([]byte, error) {
	p, err := s.program(ctx, versionRef{req.MethodID, req.Version})
	if err != nil {
		return nil, err
	}
	in := Input{Purpose: PurposeSCP81PSK, Identity: req.Identity, ICCID: req.Card.ICCID, IMSI: req.Card.IMSI, EID: req.Card.EID,
		KVN: req.Ref.KVN, KID: req.Ref.KID}
	return p.Run(ctx, in, func(ctx context.Context, label string) (MasterKey, error) {
		if !slices.Contains(req.MasterKeys, label) {
			return nil, scriptErr("the card may not use master key %q", clip(label))
		}
		return s.openMasterKey(ctx, label)
	})
}

// program returns a compiled version. Before its first use on an engine its
// test vectors run again: another build of the engine may have another
// interpreter than the one the version was activated on.
func (s *Service) program(ctx context.Context, ref versionRef) (*Program, error) {
	s.mu.Lock()
	p := s.progs[ref]
	s.mu.Unlock()
	if p != nil {
		return p, nil
	}
	ch := s.flight.DoChan(fmt.Sprintf("%s/%d", ref.method, ref.version), func() (any, error) {
		// Not the context of the card that came first: others wait for it too.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		v, err := s.version(ctx, ref)
		if err != nil {
			return nil, err
		}
		p, results, err := v.test(ctx)
		if err != nil {
			return nil, err
		}
		for _, r := range results {
			if !r.OK {
				if p.stuck.Load() {
					s.mu.Lock()
					s.keep(ref, p)
					s.mu.Unlock()
				}
				return nil, fmt.Errorf("derive: version %d of method %s fails test vector %q on this engine: %s", ref.version, ref.method, r.Name, r.Error)
			}
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		s.keep(ref, p)
		return p, nil
	})
	select {
	case r := <-ch:
		if r.Err != nil {
			return nil, r.Err
		}
		return r.Val.(*Program), nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// keep stores a compiled version. One that did not stop stays for good: only
// its entry says that it must not run again.
func (s *Service) keep(ref versionRef, p *Program) {
	if len(s.progs) >= maxPrograms {
		for k, old := range s.progs {
			if !old.stuck.Load() {
				delete(s.progs, k)
				break
			}
		}
	}
	s.progs[ref] = p
}

// ---- methods ----

// Method is a named derivation method.
type Method struct {
	ID            uuid.UUID `json:"id"`
	Name          string    `json:"name"`
	Description   string    `json:"description"`
	ActiveVersion *int      `json:"active_version"`
	LatestVersion int       `json:"latest_version"`
	CreatedBy     *string   `json:"created_by"`
	CreatedAt     time.Time `json:"created_at"`
	UpdatedAt     time.Time `json:"updated_at"`
}

// Version is one version of a method's script. It never changes.
type Version struct {
	MethodID  uuid.UUID `json:"method_id"`
	Version   int       `json:"version"`
	Active    bool      `json:"active"`
	Source    string    `json:"source,omitempty"`
	SHA256    string    `json:"sha256"` // of the source
	Vectors   []Vector  `json:"vectors,omitempty"`
	CreatedBy *string   `json:"created_by"`
	CreatedAt time.Time `json:"created_at"`
}

// test compiles the version and runs its vectors.
func (v *Version) test(ctx context.Context) (*Program, []VectorResult, error) {
	p, err := Compile(v.Source)
	if err != nil {
		return nil, nil, err
	}
	res, _ := p.RunVectors(ctx, v.Vectors)
	return p, res, nil
}

const methodColumns = `m.id, m.name, m.description, m.active_version, m.created_by, m.created_at, m.updated_at,
	(SELECT COALESCE(max(version), 0) FROM derivation_method_versions v WHERE v.method_id = m.id) AS latest_version`

// Methods lists the methods by name.
func (s *Service) Methods(ctx context.Context) ([]Method, error) {
	out := []Method{}
	err := s.db.WithContext(ctx).Raw(`SELECT ` + methodColumns + ` FROM derivation_methods m ORDER BY m.name`).Scan(&out).Error
	return out, err
}

// Method returns one.
func (s *Service) Method(ctx context.Context, id uuid.UUID) (*Method, error) {
	return method(s.db.WithContext(ctx), id)
}

func method(db *gorm.DB, id uuid.UUID) (*Method, error) {
	var m Method
	res := db.Raw(`SELECT `+methodColumns+` FROM derivation_methods m WHERE m.id = ?`, id).Scan(&m)
	if res.Error != nil {
		return nil, res.Error
	}
	if res.RowsAffected == 0 {
		return nil, &Problem{NotFound, "No derivation method with this ID."}
	}
	return &m, nil
}

type versionRow struct {
	MethodID  uuid.UUID
	Version   int
	Active    bool
	Source    string
	Sha256    []byte
	Vectors   string
	CreatedBy *string
	CreatedAt time.Time
}

func (r *versionRow) view() *Version {
	return &Version{MethodID: r.MethodID, Version: r.Version, Active: r.Active, Source: r.Source, SHA256: hex.EncodeToString(r.Sha256),
		CreatedBy: r.CreatedBy, CreatedAt: r.CreatedAt.UTC()}
}

const versionColumns = `v.method_id, v.version, v.source_sha256 AS sha256, v.created_by, v.created_at,
	COALESCE(m.active_version = v.version, false) AS active`

// Versions lists the versions of a method, newest first, without their text.
func (s *Service) Versions(ctx context.Context, id uuid.UUID) ([]*Version, error) {
	if _, err := s.Method(ctx, id); err != nil {
		return nil, err
	}
	var rows []versionRow
	if err := s.db.WithContext(ctx).Raw(`SELECT `+versionColumns+` FROM derivation_method_versions v
		JOIN derivation_methods m ON m.id = v.method_id WHERE v.method_id = ? ORDER BY v.version DESC`, id).Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]*Version, len(rows))
	for i := range rows {
		out[i] = rows[i].view()
	}
	return out, nil
}

// Version returns one version with its text and vectors.
func (s *Service) Version(ctx context.Context, id uuid.UUID, version int) (*Version, error) {
	return s.version(ctx, versionRef{id, version})
}

func (s *Service) version(ctx context.Context, ref versionRef) (*Version, error) {
	var row versionRow
	res := s.db.WithContext(ctx).Raw(`SELECT `+versionColumns+`, v.source, v.vectors FROM derivation_method_versions v
		JOIN derivation_methods m ON m.id = v.method_id WHERE v.method_id = ? AND v.version = ?`, ref.method, ref.version).Scan(&row)
	if res.Error != nil {
		return nil, fmt.Errorf("derive: load method: %w", res.Error)
	}
	if res.RowsAffected == 0 {
		return nil, &Problem{NotFound, "No such version of this derivation method."}
	}
	sum := sha256.Sum256([]byte(row.Source))
	if !equalBytes(sum[:], row.Sha256) {
		return nil, fmt.Errorf("derive: version %d of method %s does not match its hash", ref.version, ref.method)
	}
	vs, err := ParseVectors(row.Vectors)
	if err != nil {
		return nil, err
	}
	v := row.view()
	v.Vectors = vs
	return v, nil
}

// Draft is a new version as an admin gives it.
type Draft struct {
	Source  string   `json:"source"`
	Vectors []Vector `json:"vectors"`
}

var methodNameRE = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,63}$`)

// testKeysLock orders what compares test keys with master keys.
const testKeysLock = 74022

// checkDraft compiles the script and checks the vectors' form, and that no
// test key is a master key in use.
func checkDraft(ctx context.Context, tx *gorm.DB, d *Draft) error {
	if _, err := Compile(d.Source); err != nil {
		return invalid("The script does not compile: %s.", err)
	}
	if err := CheckVectors(d.Vectors); err != nil {
		return invalid("%s.", err)
	}
	return checkTestKeys(ctx, tx, d.Vectors)
}

// checkTestKeys refuses a key that has the check value of a stored master
// key: test vectors are stored and shown in clear.
func checkTestKeys(ctx context.Context, tx *gorm.DB, vs []Vector) error {
	for _, v := range vs {
		for label, k := range v.Keys {
			if _, err := k.open(); err != nil {
				return invalid("Test key %s: %s.", label, err)
			}
			// As a key of every algorithm: the same bytes may be a master key of another.
			for _, alg := range []string{AlgAES, AlgDES, AlgHMAC} {
				key, err := TestKey{Algorithm: alg, Value: k.Value}.open()
				if err != nil {
					continue // no key of this algorithm
				}
				for _, m := range KCVMethods(alg) {
					kcv, err := KCV(ctx, key, m)
					if err != nil {
						return err
					}
					var n int64
					if err := tx.Raw(`SELECT count(*) FROM master_keys WHERE algorithm = ? AND kcv_method = ? AND kcv = ?`, alg, m, kcv).Scan(&n).Error; err != nil {
						return err
					}
					if n > 0 {
						return invalid("Test key %s has the check value of a stored master key. Use made-up keys: test vectors are stored in clear.", label)
					}
				}
				key.Close()
			}
		}
	}
	return nil
}

func insertVersion(tx *gorm.DB, id uuid.UUID, version int, d *Draft, actor string) error {
	vec, err := json.Marshal(d.Vectors)
	if err != nil {
		return err
	}
	sum := sha256.Sum256([]byte(d.Source))
	return tx.Exec(`INSERT INTO derivation_method_versions (method_id, version, source, source_sha256, vectors, created_by) VALUES (?, ?, ?, ?, ?, ?)`,
		id, version, d.Source, sum[:], string(vec), actor).Error
}

// CreateMethod stores a method with its version 1, not active yet.
func (s *Service) CreateMethod(ctx context.Context, name, description string, d *Draft, actor string) (*Method, error) {
	if !methodNameRE.MatchString(name) {
		return nil, invalid("A method name has 1 to 64 characters of a-z 0-9 . _ - and starts with a letter or digit.")
	}
	if len(description) > 1000 {
		return nil, invalid("The description has at most 1000 characters.")
	}
	var m *Method
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`SELECT pg_advisory_xact_lock(?)`, testKeysLock).Error; err != nil {
			return err
		}
		if err := checkDraft(ctx, tx, d); err != nil {
			return err
		}
		id := uuid.New()
		res := tx.Exec(`INSERT INTO derivation_methods (id, name, description, created_by) VALUES (?, ?, ?, ?) ON CONFLICT (name) DO NOTHING`,
			id, name, description, actor)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return conflict("A derivation method named %q already exists.", name)
		}
		if err := insertVersion(tx, id, 1, d, actor); err != nil {
			return err
		}
		var err error
		m, err = method(tx, id)
		return err
	})
	return m, err
}

// AddVersion stores a new version, not active yet.
func (s *Service) AddVersion(ctx context.Context, id uuid.UUID, d *Draft, actor string) (*Version, error) {
	version := 0
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`SELECT pg_advisory_xact_lock(?)`, testKeysLock).Error; err != nil {
			return err
		}
		if err := tx.Exec(`SELECT 1 FROM derivation_methods WHERE id = ? FOR UPDATE`, id).Error; err != nil {
			return err
		}
		m, err := method(tx, id)
		if err != nil {
			return err
		}
		if err := checkDraft(ctx, tx, d); err != nil {
			return err
		}
		version = m.LatestVersion + 1
		if err := insertVersion(tx, id, version, d, actor); err != nil {
			return err
		}
		return tx.Exec(`UPDATE derivation_methods SET updated_at = now() WHERE id = ?`, id).Error
	})
	if err != nil {
		return nil, err
	}
	return s.Version(ctx, id, version)
}

// Activate runs the version's test vectors and makes it the one all engines
// use. An older version can be activated again. ok is false, and nothing has
// changed, if a vector failed.
func (s *Service) Activate(ctx context.Context, id uuid.UUID, version int) (results []VectorResult, ok bool, err error) {
	v, err := s.Version(ctx, id, version)
	if err != nil {
		return nil, false, err
	}
	_, results, err = v.test(ctx)
	if err != nil {
		return nil, false, invalid("The script does not compile: %s.", err)
	}
	for _, r := range results {
		if !r.OK {
			return results, false, nil
		}
	}
	res := s.db.WithContext(ctx).Exec(`UPDATE derivation_methods SET active_version = ?, updated_at = now() WHERE id = ?`, version, id)
	if res.Error != nil {
		return nil, false, res.Error
	}
	if res.RowsAffected == 0 {
		return nil, false, &Problem{NotFound, "No derivation method with this ID."}
	}
	return results, true, nil
}

// DeleteMethod removes a method no card uses, with its versions.
func (s *Service) DeleteMethod(ctx context.Context, id uuid.UUID) (*Method, error) {
	var m *Method
	err := s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`SELECT 1 FROM derivation_methods WHERE id = ? FOR UPDATE`, id).Error; err != nil {
			return err
		}
		var err error
		if m, err = method(tx, id); err != nil {
			return err
		}
		var used bool
		if err := tx.Raw(`SELECT EXISTS (SELECT 1 FROM scp81_cards WHERE psk_method_id = ?)`, id).Scan(&used).Error; err != nil {
			return err
		}
		if used {
			return conflict("Cards use this derivation method.")
		}
		if err := tx.Exec(`UPDATE derivation_methods SET active_version = NULL WHERE id = ?`, id).Error; err != nil {
			return err
		}
		return tx.Exec(`DELETE FROM derivation_methods WHERE id = ?`, id).Error
	})
	return m, err
}

// DryRun compiles a script and runs it with the test keys given, never with
// a stored master key.
func (s *Service) DryRun(ctx context.Context, d *Draft) ([]VectorResult, error) {
	if len(d.Vectors) == 0 || len(d.Vectors) > MaxVectors {
		return nil, invalid("Give 1 to %d test vectors.", MaxVectors)
	}
	for i := range d.Vectors {
		if err := d.Vectors[i].Check(false); err != nil {
			return nil, invalid("Test vector %d: %s.", i+1, err)
		}
	}
	p, err := Compile(d.Source)
	if err != nil {
		return nil, invalid("The script does not compile: %s.", err)
	}
	if err := checkTestKeys(ctx, s.db.WithContext(ctx), d.Vectors); err != nil {
		return nil, err
	}
	res, _ := p.RunVectors(ctx, d.Vectors)
	return res, nil
}

// ---- master keys ----

// MasterKeyInfo describes a stored master key, never its value.
type MasterKeyInfo struct {
	Label     string    `json:"label"`
	Algorithm string    `json:"algorithm"`
	Provider  string    `json:"provider"`
	Length    *int      `json:"length,omitempty"`
	HSMLabel  *string   `json:"hsm_label,omitempty"`
	KCV       string    `json:"kcv"`
	KCVMethod string    `json:"kcv_method"`
	CreatedBy *string   `json:"created_by"`
	CreatedAt time.Time `json:"created_at"`
}

type masterRow struct {
	Label      string
	Algorithm  string
	Provider   string
	KeyLength  *int
	WrappedKey []byte
	WrapKeyID  *string
	HsmLabel   *string `gorm:"column:hsm_label"`
	Kcv        []byte  `gorm:"column:kcv"`
	KcvMethod  string  `gorm:"column:kcv_method"`
	CreatedBy  *string
	CreatedAt  time.Time
}

func (r *masterRow) info() MasterKeyInfo {
	return MasterKeyInfo{Label: r.Label, Algorithm: r.Algorithm, Provider: r.Provider, Length: r.KeyLength, HSMLabel: r.HsmLabel,
		KCV: hex.EncodeToString(r.Kcv), KCVMethod: r.KcvMethod, CreatedBy: r.CreatedBy, CreatedAt: r.CreatedAt.UTC()}
}

// MasterKeys lists the master keys by label.
func (s *Service) MasterKeys(ctx context.Context) ([]MasterKeyInfo, error) {
	var rows []masterRow
	if err := s.db.WithContext(ctx).Raw(`SELECT * FROM master_keys ORDER BY label`).Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]MasterKeyInfo, len(rows))
	for i := range rows {
		out[i] = rows[i].info()
	}
	return out, nil
}

// openMasterKey reads the key's row on each use, so a key added or removed
// through any engine counts at once.
func (s *Service) openMasterKey(ctx context.Context, label string) (MasterKey, error) {
	var r masterRow
	res := s.db.WithContext(ctx).Raw(`SELECT * FROM master_keys WHERE label = ?`, label).Scan(&r)
	if res.Error != nil {
		return nil, fmt.Errorf("derive: load master key: %w", res.Error)
	}
	if res.RowsAffected == 0 {
		return nil, fmt.Errorf("derive: there is no master key %q", clip(label))
	}
	if r.Provider == ProviderSoftware {
		v, err := s.keys.UnwrapMasterKey(r.Label, r.Algorithm, *r.WrapKeyID, r.WrappedKey)
		if err != nil {
			return nil, err
		}
		return NewSoftKey(r.Algorithm, v)
	}
	return s.openHSM(ctx, &r)
}

// openHSM opens the key. Its check value is compared with what the HSM has: the
// engines may be connected to different HSMs, and a key can be replaced under
// its name.
func (s *Service) openHSM(ctx context.Context, r *masterRow) (MasterKey, error) {
	if s.HSM() != r.Provider {
		return nil, fmt.Errorf("derive: master key %s is in an HSM (%s) this engine is not connected to (%s)", r.Label, r.Provider, EnvHSM)
	}
	k, err := s.hsm.Open(ctx, KeyRef{Label: *r.HsmLabel, Algorithm: r.Algorithm, ID: r.Label + " " + r.CreatedAt.String(),
		Check: func(ctx context.Context, k MasterKey) error {
			kcv, err := KCV(ctx, k, r.KcvMethod)
			if err == nil && !equalBytes(kcv, r.Kcv) {
				err = errors.New("the HSM has another key under this name: its check value differs")
			}
			return err
		}})
	if err != nil {
		return nil, fmt.Errorf("derive: master key %s: %w", r.Label, err)
	}
	return &hsmKey{MasterKey: k, label: r.Label}, nil
}

// hsmKey is a master key in an HSM. An operation that fails with ErrRetry is
// repeated once.
type hsmKey struct {
	MasterKey
	label string
}

func (h *hsmKey) do(f func(MasterKey) ([]byte, error)) ([]byte, error) {
	b, err := f(h.MasterKey)
	if errors.Is(err, ErrRetry) {
		b, err = f(h.MasterKey)
	}
	if err != nil {
		return nil, fmt.Errorf("derive: master key %s: %w", h.label, err)
	}
	return b, nil
}

func (h *hsmKey) Encrypt(ctx context.Context, mode Mode, iv, data []byte) ([]byte, error) {
	return h.do(func(k MasterKey) ([]byte, error) { return k.Encrypt(ctx, mode, iv, data) })
}

func (h *hsmKey) CMAC(ctx context.Context, data []byte) ([]byte, error) {
	return h.do(func(k MasterKey) ([]byte, error) { return k.CMAC(ctx, data) })
}

func (h *hsmKey) HMAC(ctx context.Context, hash string, data []byte) ([]byte, error) {
	return h.do(func(k MasterKey) ([]byte, error) { return k.HMAC(ctx, hash, data) })
}

// NewMasterKey is a master key to store. For provider software one of Value
// and Wrapped; for an HSM the key's name there.
type NewMasterKey struct {
	Label     string
	Algorithm string
	Provider  string
	Value     []byte // taken over and wiped
	Wrapped   *keystore.TransportWrapped
	HSMLabel  string
	KCV       []byte
	KCVMethod string // "": any of the algorithm
}

// AddMasterKey stores a master key. Its check value is required: one wrong
// digit would make every card of the key unreachable. A label is never
// overwritten; a new key gets a new label.
func (s *Service) AddMasterKey(ctx context.Context, n NewMasterKey, actor string) (*MasterKeyInfo, error) {
	defer clear(n.Value)
	if err := CheckLabel(n.Label); err != nil {
		return nil, invalid("%s.", err)
	}
	methods := KCVMethods(n.Algorithm)
	if methods == nil {
		return nil, invalid("algorithm must be aes, des or hmac.")
	}
	if n.KCVMethod != "" {
		if !slices.Contains(methods, n.KCVMethod) {
			return nil, invalid("kcv_method %q does not apply to %s master keys (%s).", clip(n.KCVMethod), n.Algorithm, strings.Join(methods, ", "))
		}
		methods = []string{n.KCVMethod}
	}
	if len(n.KCV) != 3 {
		return nil, invalid("kcv is required: the 3-byte check value of the key.")
	}
	r := masterRow{Label: n.Label, Algorithm: n.Algorithm, Provider: n.Provider, Kcv: n.KCV}
	var k MasterKey
	switch {
	case n.Provider == ProviderSoftware:
		if n.HSMLabel != "" || (n.Value == nil) == (n.Wrapped == nil) {
			return nil, invalid("A software master key needs value or wrapped, one of the two.")
		}
		value := n.Value
		if n.Wrapped != nil {
			var err error
			if value, err = s.keys.TransportValue(*n.Wrapped); err != nil {
				return nil, invalid("%s.", err)
			}
		}
		defer clear(value)
		soft, err := NewSoftKey(n.Algorithm, value)
		if err != nil {
			return nil, invalid("%s.", err)
		}
		wrapped, id, err := s.keys.WrapMasterKey(n.Label, n.Algorithm, value)
		if err != nil {
			return nil, err
		}
		length := len(value)
		r.KeyLength, r.WrappedKey, r.WrapKeyID, k = &length, wrapped, &id, soft
	case s.hsm != nil && n.Provider == s.hsm.Name():
		if n.Value != nil || n.Wrapped != nil || n.HSMLabel == "" || len(n.HSMLabel) > 128 {
			return nil, invalid("A master key in an HSM needs hsm_label, its name there, and no value.")
		}
		var err error
		if k, err = s.hsm.Open(ctx, KeyRef{Label: n.HSMLabel, Algorithm: n.Algorithm}); err != nil {
			return nil, invalid("The HSM: %s.", clip(err.Error()))
		}
		r.HsmLabel = &n.HSMLabel
	default:
		return nil, invalid("provider must be software%s.", map[bool]string{true: " or " + s.HSM()}[s.hsm != nil])
	}
	defer k.Close()
	// Before the transaction, as an HSM may take its time or hang.
	kcvOf := func(m string) (kcv []byte, err error) {
		if n.Provider == ProviderSoftware {
			return KCV(ctx, k, m)
		}
		kcv, err = inTime(ctx, func(ctx context.Context) ([]byte, error) { return KCV(ctx, k, m) })
		if err != nil {
			return nil, invalid("The HSM: %s.", clip(err.Error()))
		}
		return kcv, nil
	}
	for _, m := range methods {
		kcv, err := kcvOf(m)
		if err != nil {
			return nil, err
		}
		if equalBytes(kcv, n.KCV) {
			r.KcvMethod = m
			break
		}
	}
	if r.KcvMethod == "" {
		return nil, invalid("The check value is not that of the key.")
	}
	asTest, err := kcvOf(KCVMethods(n.Algorithm)[0])
	if err != nil {
		return nil, err
	}
	var info *MasterKeyInfo
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`SELECT pg_advisory_xact_lock(?)`, testKeysLock).Error; err != nil {
			return err
		}
		if err := checkNotTestKey(ctx, tx, n.Algorithm, asTest); err != nil {
			return err
		}
		res := tx.Exec(`INSERT INTO master_keys (label, algorithm, provider, key_length, wrapped_key, wrap_key_id, hsm_label, kcv, kcv_method, created_by)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?) ON CONFLICT (label) DO NOTHING`,
			r.Label, r.Algorithm, r.Provider, r.KeyLength, r.WrappedKey, r.WrapKeyID, r.HsmLabel, r.Kcv, r.KcvMethod, actor)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return conflict("There is a master key %s already. A new key needs a new label.", r.Label)
		}
		var row masterRow
		if err := tx.Raw(`SELECT * FROM master_keys WHERE label = ?`, r.Label).Scan(&row).Error; err != nil {
			return err
		}
		i := row.info()
		info = &i
		return nil
	})
	return info, err
}

// checkNotTestKey refuses a master key that stands in a test vector, in clear.
// want is its check value by the first method of the algorithm.
func checkNotTestKey(ctx context.Context, tx *gorm.DB, alg string, want []byte) error {
	var texts []string
	if err := tx.Raw(`SELECT vectors FROM derivation_method_versions`).Scan(&texts).Error; err != nil {
		return err
	}
	method := KCVMethods(alg)[0]
	for _, text := range texts {
		vs, err := ParseVectors(text)
		if err != nil {
			return err
		}
		for _, v := range vs {
			for _, tk := range v.Keys {
				key, err := TestKey{Algorithm: alg, Value: tk.Value}.open()
				if err != nil {
					continue // no key of this algorithm
				}
				kcv, err := KCV(ctx, key, method)
				key.Close()
				if err != nil {
					return err
				}
				if equalBytes(kcv, want) {
					return invalid("This key has the check value of a test key in the test vectors of a derivation method. Those are stored in clear, so it cannot be a master key.")
				}
			}
		}
	}
	return nil
}

// DeleteMasterKey removes a master key no card may use.
func (s *Service) DeleteMasterKey(ctx context.Context, label string) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var found []string
		if err := tx.Raw(`SELECT label FROM master_keys WHERE label = ? FOR UPDATE`, label).Scan(&found).Error; err != nil {
			return err
		}
		if len(found) == 0 {
			return &Problem{NotFound, "No master key with this label."}
		}
		var used bool
		if err := tx.Raw(`SELECT EXISTS (SELECT 1 FROM scp81_cards WHERE psk_master_keys @> ARRAY[?]::text[])`, label).Scan(&used).Error; err != nil {
			return err
		}
		if used {
			return conflict("Cards use this master key.")
		}
		return tx.Exec(`DELETE FROM master_keys WHERE label = ?`, label).Error
	})
}
