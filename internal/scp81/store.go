package scp81

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"ota-platform/internal/keystore"
	"ota-platform/pkg/scp81"
)

// Store is the SCP81 data in PostgreSQL: card settings, identity map and
// session records. Keys are in the key store (keys); nothing here returns a
// key value except the pending key set PUT KEY carries.
type Store struct {
	db   *gorm.DB
	keys *keystore.Store
}

// NewStore creates a Store and hooks the identity map to PSK writes made
// through the key store (bulk imports included).
func NewStore(db *gorm.DB, keys *keystore.Store) *Store {
	s := &Store{db: db, keys: keys}
	keys.OnPSKChanged(func(ctx context.Context, tx *gorm.DB, ids []uuid.UUID) error {
		for _, id := range ids {
			if err := rebuildIdentities(ctx, tx, id.String()); err != nil {
				return err
			}
		}
		return nil
	})
	return s
}

// ErrNotConfigured is returned for a card without SCP81 settings.
var ErrNotConfigured = errors.New("scp81: the card has no SCP81 settings")

// CardConfig is a card's SCP81 settings.
type CardConfig struct {
	CardID         string `gorm:"column:card_id"`
	SDAID          []byte
	EID            string
	IdentityFormat string
	OpaqueIdentity []byte
	KVN            byte
	PSKKID         byte
	// PSKSource is stored (card_keys) or derived: by method PSKMethod, from one
	// of PSKMasterKeys.
	PSKSource     string
	PSKMethod     string
	PSKMasterKeys []string
	// Endpoint for triggers: the card's own, else its group's (Source says
	// which), else the deployment default.
	Endpoint Endpoint
	Source   string // "card", "group" or "" (deployment)
}

// Identity returns the PSK identity of key set kvn.
func (c *CardConfig) Identity(kvn byte) ([]byte, error) {
	if c.IdentityFormat == scp81.IdentityFormatOpaque {
		return c.OpaqueIdentity, nil
	}
	eid, err := scp81.EIDFromDigits(c.EID)
	if err != nil {
		return nil, err
	}
	return []byte(scp81.SGP02Identity{EID: eid, SDAID: c.SDAID, KID: c.PSKKID, KVN: kvn}.String()), nil
}

type cardRow struct {
	CardID         string  `gorm:"column:card_id"`
	SDAID          []byte  `gorm:"column:sd_aid"`
	EID            *string `gorm:"column:eid"`
	IdentityFormat string
	OpaqueIdentity []byte
	KVN            int     `gorm:"column:kvn"`
	PSKKID         int     `gorm:"column:psk_kid"`
	ConnectIP      *string `gorm:"column:connect_ip"`
	ConnectPort    *int
	HTTPHost       *string `gorm:"column:http_host"`
	PSKSource      string  `gorm:"column:psk_source"`
	PSKMethod      *string `gorm:"column:psk_method"`
	PSKMasterKeys  *string `gorm:"column:psk_master_keys"`
	GroupIP        *string
	GroupPort      *int
	GroupHost      *string
}

// CardConfig loads a card's settings and resolves its trigger endpoint.
func (s *Store) CardConfig(ctx context.Context, cardID string) (*CardConfig, error) {
	var r cardRow
	res := s.db.WithContext(ctx).Raw(`
		SELECT c.card_id::text AS card_id, c.sd_aid, c.eid, c.identity_format, c.opaque_identity, c.kvn, c.psk_kid,
		       host(c.connect_ip) AS connect_ip, c.connect_port, c.http_host,
		       c.psk_source, (SELECT d.name FROM derivation_methods d WHERE d.id = c.psk_method_id) AS psk_method,
		       array_to_string(c.psk_master_keys, ',') AS psk_master_keys,
		       host(g.connect_ip) AS group_ip, g.connect_port AS group_port, g.http_host AS group_host
		FROM scp81_cards c
		LEFT JOIN LATERAL (
			SELECT e.* FROM card_group_members m
			JOIN scp81_group_endpoints e ON e.card_group_id = m.card_group_id
			JOIN card_groups cg ON cg.id = m.card_group_id
			WHERE m.card_id = c.card_id ORDER BY cg.name LIMIT 1) g ON true
		WHERE c.card_id = ?`, cardID).Scan(&r)
	if res.Error != nil {
		return nil, fmt.Errorf("scp81: load card settings: %w", res.Error)
	}
	if res.RowsAffected == 0 {
		return nil, ErrNotConfigured
	}
	c := &CardConfig{CardID: r.CardID, SDAID: r.SDAID, IdentityFormat: r.IdentityFormat, OpaqueIdentity: r.OpaqueIdentity,
		KVN: byte(r.KVN), PSKKID: byte(r.PSKKID), PSKSource: r.PSKSource}
	if r.PSKMethod != nil {
		c.PSKMethod = *r.PSKMethod
	}
	if r.PSKMasterKeys != nil {
		c.PSKMasterKeys = strings.Split(*r.PSKMasterKeys, ",")
	}
	if r.EID != nil {
		c.EID = *r.EID
	}
	switch {
	case r.ConnectIP != nil && r.ConnectPort != nil:
		c.Endpoint, c.Source = endpointOf(*r.ConnectIP, *r.ConnectPort, r.HTTPHost), "card"
	case r.GroupIP != nil && r.GroupPort != nil:
		c.Endpoint, c.Source = endpointOf(*r.GroupIP, *r.GroupPort, r.GroupHost), "group"
		if r.HTTPHost != nil && *r.HTTPHost != "" {
			c.Endpoint.Host = *r.HTTPHost
		}
	default:
		if r.HTTPHost != nil {
			c.Endpoint.Host = *r.HTTPHost
		}
	}
	return c, nil
}

func endpointOf(ip string, port int, host *string) Endpoint {
	e := Endpoint{Port: uint16(port)}
	e.IP, _ = netip.ParseAddr(ip)
	if host != nil {
		e.Host = *host
	}
	return e
}

// CardSettings is the writable part of a card's SCP81 settings.
type CardSettings struct {
	SDAID          []byte
	EID            string
	IdentityFormat string
	OpaqueIdentity []byte
	KVN            byte
	PSKKID         byte
	ConnectIP      netip.Addr
	ConnectPort    uint16
	HTTPHost       string
	// PSKSource "stored" (default) or "derived"; a derived PSK names its
	// method and the labels of the master keys the card may use. The label in
	// the card's identity can select one of these, no other.
	PSKSource     string
	PSKMethod     string
	PSKMasterKeys []string
}

// PutCardSettings creates or replaces a card's settings and rebuilds its
// identity map.
func (s *Store) PutCardSettings(ctx context.Context, cardID string, in CardSettings) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		var ip any
		var port any
		if in.ConnectIP.IsValid() {
			ip, port = in.ConnectIP.String(), int(in.ConnectPort)
		}
		var eid, host any
		if in.EID != "" {
			eid = in.EID
		}
		if in.HTTPHost != "" {
			host = in.HTTPHost
		}
		src := in.PSKSource
		if src == "" {
			src = keystore.PSKStored
		}
		var method, masterKeys any
		switch src {
		case keystore.PSKStored:
		case keystore.PSKDerived:
			id, err := derivedSettings(tx, &in)
			if err != nil {
				return err
			}
			method, masterKeys = id, `{"`+strings.Join(in.PSKMasterKeys, `","`)+`"}` // a label has no quote
		default:
			return fmt.Errorf("scp81: psk_source must be stored or derived")
		}
		if n := len(in.OpaqueIdentity); n > maxIdentityLen {
			return fmt.Errorf("scp81: an identity has at most %d bytes, got %d", maxIdentityLen, n)
		}
		if _, ok := scp81.ParseSGP02Identity(in.OpaqueIdentity); ok && in.IdentityFormat == scp81.IdentityFormatOpaque {
			// An SGP.02-shaped identity is looked up case-insensitively (as
			// an SGP.02 identity); an opaque one must match byte for byte.
			return fmt.Errorf("scp81: the opaque identity has the SGP.02 identity format; use identity_format sgp02")
		}
		if len(in.OpaqueIdentity) > 0 {
			var owner string
			if err := tx.Raw(`SELECT card_id::text FROM scp81_cards WHERE opaque_identity = ? AND card_id <> ?`,
				in.OpaqueIdentity, cardID).Scan(&owner).Error; err != nil {
				return err
			}
			if owner != "" {
				return fmt.Errorf("scp81: PSK identity already belongs to card %s", owner)
			}
		}
		if err := tx.Exec(`
			INSERT INTO scp81_cards (card_id, sd_aid, eid, identity_format, opaque_identity, kvn, psk_kid, connect_ip, connect_port, http_host,
				psk_source, psk_method_id, psk_master_keys, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?::text[], now())
			ON CONFLICT (card_id) DO UPDATE SET sd_aid = EXCLUDED.sd_aid, eid = EXCLUDED.eid,
				identity_format = EXCLUDED.identity_format, opaque_identity = EXCLUDED.opaque_identity,
				kvn = EXCLUDED.kvn, psk_kid = EXCLUDED.psk_kid, connect_ip = EXCLUDED.connect_ip,
				connect_port = EXCLUDED.connect_port, http_host = EXCLUDED.http_host, psk_source = EXCLUDED.psk_source,
				psk_method_id = EXCLUDED.psk_method_id, psk_master_keys = EXCLUDED.psk_master_keys, updated_at = now()`,
			cardID, in.SDAID, eid, in.IdentityFormat, nilIfEmpty(in.OpaqueIdentity), int(in.KVN), int(in.PSKKID), ip, port, host,
			src, method, masterKeys).Error; err != nil {
			return fmt.Errorf("scp81: save card settings: %w", err)
		}
		return rebuildIdentities(ctx, tx, cardID)
	})
}

// derivedSettings checks the method and the master keys of a derived PSK and
// returns the method's ID. The rows stay locked until the card is stored, so
// neither can be deleted meanwhile.
func derivedSettings(tx *gorm.DB, in *CardSettings) (string, error) {
	if in.PSKMethod == "" || len(in.PSKMasterKeys) == 0 || len(in.PSKMasterKeys) > 8 {
		return "", fmt.Errorf("scp81: a derived PSK needs a method and 1 to 8 master keys")
	}
	var m struct {
		ID            string
		ActiveVersion *int
	}
	res := tx.Raw(`SELECT id::text AS id, active_version FROM derivation_methods WHERE name = ? FOR KEY SHARE`, in.PSKMethod).Scan(&m)
	if res.Error != nil {
		return "", res.Error
	}
	if res.RowsAffected == 0 {
		return "", fmt.Errorf("scp81: there is no derivation method %q", in.PSKMethod)
	}
	if m.ActiveVersion == nil {
		return "", fmt.Errorf("scp81: derivation method %q has no active version", in.PSKMethod)
	}
	seen := map[string]bool{}
	for _, l := range in.PSKMasterKeys {
		if seen[l] {
			return "", fmt.Errorf("scp81: master key %q is named twice", l)
		}
		seen[l] = true
		var found []string
		if err := tx.Raw(`SELECT label FROM master_keys WHERE label = ? FOR KEY SHARE`, l).Scan(&found).Error; err != nil {
			return "", err
		}
		if len(found) == 0 {
			return "", fmt.Errorf("scp81: there is no master key %q", l)
		}
	}
	return m.ID, nil
}

func nilIfEmpty(b []byte) any {
	if len(b) == 0 {
		return nil
	}
	return b
}

// PutKeyset replaces key set kvn of a card with the given clear keys
// (status active or pending; KCVs computed) and rebuilds its identity map.
func (s *Store) PutKeyset(ctx context.Context, cardID string, kvn byte, status string, keys []keystore.KeyValue) error {
	if status != keystore.StatusActive && status != keystore.StatusPending {
		return fmt.Errorf("status must be active or pending")
	}
	id, err := uuid.Parse(cardID)
	if err != nil {
		return err
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`DELETE FROM card_keys WHERE card_id = ? AND kvn = ?`, cardID, int(kvn)).Error; err != nil {
			return err
		}
		for i := range keys {
			keys[i].KVN, keys[i].Status = kvn, status
		}
		if err := s.keys.PutKeys(ctx, tx, id, "api:scp81", keys); err != nil {
			return err
		}
		return rebuildIdentities(ctx, tx, cardID)
	})
}

// Keys lists a card's keys (metadata and KCVs, not values).
func (s *Store) Keys(ctx context.Context, cardID string) ([]keystore.KeyInfo, error) {
	id, err := uuid.Parse(cardID)
	if err != nil {
		return nil, err
	}
	return s.keys.Infos(ctx, s.db, id)
}

// pendingRevisionSQL fingerprints a pending key set: its rows' key
// identifiers, types and wrapped values (each wrap has a fresh nonce, so any
// re-import changes it). No key material is revealed by it.
const pendingRevisionSQL = `SELECT coalesce(encode(sha256(string_agg(convert_to(kid::text || ':' || key_type || ':', 'UTF8') || wrapped_key,
	'\x00'::bytea ORDER BY kid)), 'hex'), '') FROM card_keys WHERE card_id = ? AND kvn = ? AND status = 'pending'`

// PendingKeyset returns the clear keys of a pending key set, for PUT KEY,
// and the set's revision, read in one snapshot. The caller zeroizes the
// values.
func (s *Store) PendingKeyset(ctx context.Context, cardID string, kvn byte) (keys []keystore.KeyValue, revision string, err error) {
	id, err := uuid.Parse(cardID)
	if err != nil {
		return nil, "", err
	}
	err = s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Raw(pendingRevisionSQL, cardID, int(kvn)).Scan(&revision).Error; err != nil {
			return err
		}
		keys, err = s.keys.Values(ctx, tx, id, kvn, []string{keystore.StatusPending}, nil)
		return err
	}, &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	return keys, revision, err
}

// ActivateKeyset makes key set newKVN the card's active one after the card
// accepted it, and retires oldKVN. kids are the key identifiers PUT KEY
// carried and revision the pending set's revision when it was built: if the
// set was replaced since (a new import), the card holds other keys than the
// pending ones and nothing is activated. Only the rows sent are activated: a
// pending row inserted meanwhile (row locks do not stop inserts) stays
// pending.
func (s *Store) ActivateKeyset(ctx context.Context, cardID string, newKVN, oldKVN byte, kids []byte, revision string) error {
	if len(kids) == 0 || revision == "" {
		return fmt.Errorf("scp81: no key set sent to activate")
	}
	ids := make([]int, len(kids))
	for i, k := range kids {
		ids[i] = int(k)
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`SELECT 1 FROM card_keys WHERE card_id = ? AND kvn = ? AND status = 'pending' FOR UPDATE`, cardID, int(newKVN)).Error; err != nil {
			return err
		}
		var now string
		if err := tx.Raw(pendingRevisionSQL, cardID, int(newKVN)).Scan(&now).Error; err != nil {
			return err
		}
		if now != revision {
			return fmt.Errorf("scp81: pending key set %02X changed after PUT KEY was sent; not activated", newKVN)
		}
		res := tx.Exec(`UPDATE card_keys SET status = 'active', updated_at = now() WHERE card_id = ? AND kvn = ? AND status = 'pending' AND kid IN ?`,
			cardID, int(newKVN), ids)
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected != int64(len(ids)) {
			return fmt.Errorf("scp81: pending key set %02X changed after PUT KEY was sent; not activated", newKVN)
		}
		if newKVN != oldKVN {
			if err := tx.Exec(`UPDATE card_keys SET status = 'retired', updated_at = now() WHERE card_id = ? AND kvn = ?`, cardID, int(oldKVN)).Error; err != nil {
				return err
			}
		}
		if err := tx.Exec(`UPDATE scp81_cards SET kvn = ?, updated_at = now() WHERE card_id = ?`, int(newKVN), cardID).Error; err != nil {
			return err
		}
		return rebuildIdentities(ctx, tx, cardID)
	})
}

// rebuildIdentities rewrites the card's identity rows from its settings and
// keys: SGP.02 cards get one identity per active or pending PSK (the KVN is
// part of the identity), opaque identities point at the active key set. A
// card whose PSK is derived has no PSK row: its identity points at its
// configured key set.
func rebuildIdentities(ctx context.Context, tx *gorm.DB, cardID string) error {
	if err := tx.Exec(`DELETE FROM scp81_identities WHERE card_id = ?`, cardID).Error; err != nil {
		return err
	}
	st := &Store{db: tx}
	cfg, err := st.CardConfig(ctx, cardID)
	if errors.Is(err, ErrNotConfigured) {
		return nil
	}
	if err != nil {
		return err
	}
	var psks []struct {
		KVN int `gorm:"column:kvn"`
		KID int `gorm:"column:kid"`
	}
	if cfg.PSKSource == keystore.PSKDerived {
		psks = append(psks, struct {
			KVN int `gorm:"column:kvn"`
			KID int `gorm:"column:kid"`
		}{int(cfg.KVN), int(cfg.PSKKID)})
	} else if err := tx.Raw(`SELECT kvn, kid FROM card_keys WHERE card_id = ? AND key_type = 'scp81_psk' AND status IN ('active', 'pending') AND kid = ?`,
		cardID, int(cfg.PSKKID)).Scan(&psks).Error; err != nil {
		return err
	}
	for _, p := range psks {
		if cfg.IdentityFormat == scp81.IdentityFormatOpaque && p.KVN != int(cfg.KVN) {
			continue
		}
		id, err := cfg.Identity(byte(p.KVN))
		if err != nil {
			return err
		}
		key, _ := scp81.LookupKey(id)
		var owner string
		if err := tx.Raw(`SELECT card_id::text FROM scp81_identities WHERE lookup_key = ?`, key).Scan(&owner).Error; err != nil {
			return err
		}
		if owner != "" {
			return fmt.Errorf("scp81: PSK identity already belongs to card %s", owner)
		}
		if err := tx.Exec(`INSERT INTO scp81_identities (card_id, kvn, kid, lookup_key, identity) VALUES (?, ?, ?, ?, ?)`,
			cardID, p.KVN, p.KID, key, id).Error; err != nil {
			return err
		}
	}
	return nil
}

// PutGroupEndpoint sets (or with an invalid IP, removes) a card group's
// trigger endpoint.
func (s *Store) PutGroupEndpoint(ctx context.Context, groupID string, e Endpoint) error {
	if !e.IP.IsValid() {
		return s.db.WithContext(ctx).Exec(`DELETE FROM scp81_group_endpoints WHERE card_group_id = ?`, groupID).Error
	}
	var host any
	if e.Host != "" {
		host = e.Host
	}
	return s.db.WithContext(ctx).Exec(`
		INSERT INTO scp81_group_endpoints (card_group_id, connect_ip, connect_port, http_host, updated_at) VALUES (?, ?, ?, ?, now())
		ON CONFLICT (card_group_id) DO UPDATE SET connect_ip = EXCLUDED.connect_ip, connect_port = EXCLUDED.connect_port,
			http_host = EXCLUDED.http_host, updated_at = now()`, groupID, e.IP.String(), int(e.Port), host).Error
}

// GroupEndpoint returns a card group's trigger endpoint, if any.
func (s *Store) GroupEndpoint(ctx context.Context, groupID string) (*Endpoint, error) {
	var r struct {
		IP   string
		Port int
		Host *string
	}
	res := s.db.WithContext(ctx).Raw(`SELECT host(connect_ip) AS ip, connect_port AS port, http_host AS host FROM scp81_group_endpoints WHERE card_group_id = ?`, groupID).Scan(&r)
	if res.Error != nil || res.RowsAffected == 0 {
		return nil, res.Error
	}
	e := endpointOf(r.IP, r.Port, r.Host)
	return &e, nil
}

var errNoPlan = errors.New("scp81: the campaign has no SCP81 plan")

// PlanFor loads the SCP81 plan of a campaign.
func (s *Store) PlanFor(ctx context.Context, campaignID string) (*Plan, error) {
	var row struct {
		TemplateParams []byte `gorm:"column:template_params"`
	}
	if err := s.db.WithContext(ctx).Raw(`SELECT template_params FROM campaigns WHERE id = ? AND campaign_type = 'scp81'`, campaignID).Scan(&row).Error; err != nil {
		return nil, err
	}
	raw := row.TemplateParams
	var tp struct {
		SCP81 *Plan `json:"scp81"`
	}
	if len(raw) == 0 || json.Unmarshal(raw, &tp) != nil || tp.SCP81 == nil {
		return nil, fmt.Errorf("%w: %s", errNoPlan, campaignID)
	}
	if err := tp.SCP81.Validate(); err != nil {
		return nil, err
	}
	return tp.SCP81, nil
}

// SessionRecord is a stored admin session.
type SessionRecord struct {
	ID           string          `json:"id"`
	CampaignID   *string         `json:"campaign_id"`
	CardID       string          `json:"card_id"`
	TriggerMsgID *string         `json:"trigger_msg_id"`
	Attempt      int             `json:"attempt"`
	Status       string          `json:"status"`
	KVN          *int            `gorm:"column:kvn" json:"kvn"`
	KID          *int            `gorm:"column:kid" json:"kid"`
	Cipher       *string         `json:"cipher"`
	TLSVersion   *string         `json:"tls_version"`
	Peer         *string         `json:"peer"`
	MaxFragment  *int            `json:"max_fragment_length"`
	AgentID      *string         `json:"agent_id"`
	Resumes      int             `json:"resumes"`
	Steps        json.RawMessage `json:"steps"`
	Error        *string         `json:"error"`
	CreatedAt    time.Time       `json:"created_at"`
	FinishedAt   *time.Time      `json:"finished_at"`
}

// hadSession reports whether the trigger has led to a session.
func (s *Store) hadSession(ctx context.Context, cardID, msgID string) (bool, error) {
	var had bool
	err := s.db.WithContext(ctx).Raw(`SELECT EXISTS (SELECT 1 FROM scp81_sessions WHERE card_id = ? AND trigger_msg_id = ?)`, cardID, msgID).Scan(&had).Error
	return had, err
}

// insertSession records the session, on disk when it returns: after a crash this
// says that the trigger was used. It fails if fence says that another engine has
// the card now, which then may have used the trigger.
func (s *Store) insertSession(ctx context.Context, sess *session, fence func(tx *gorm.DB, cardID string) error) error {
	ci := sess.info
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`SET LOCAL synchronous_commit = on`).Error; err != nil {
			return err
		}
		if err := fence(tx, sess.p.cardID); err != nil {
			return err
		}
		return tx.Exec(`
		INSERT INTO scp81_sessions (id, campaign_id, card_id, trigger_msg_id, attempt, status, kvn, kid, cipher, tls_version, peer, max_fragment, agent_id, created_at)
		VALUES (?, ?, ?, ?, ?, 'connected', ?, ?, ?, ?, ?, ?, ?, ?)`,
			sess.id, sess.p.campaignID, sess.p.cardID, nilIfBlank(sess.p.msgID), sess.p.attempt, int(ci.Ref.KVN), int(ci.Ref.KID),
			ci.Cipher, ci.Version, ci.Peer, ci.MFL, nilIfBlank(sess.agentID), sess.started).Error
	})
}

func (s *Store) updateSession(ctx context.Context, id, status string, resumes int, steps []StepResult, errText string, finished bool) error {
	js, err := json.Marshal(steps)
	if err != nil {
		return err
	}
	var fin any
	if finished {
		fin = time.Now()
	}
	return s.db.WithContext(ctx).Exec(`UPDATE scp81_sessions SET status = ?, resumes = ?, steps = ?, error = ?, finished_at = COALESCE(?, finished_at) WHERE id = ?`,
		status, resumes, js, nilIfBlank(errText), fin, id).Error
}

func nilIfBlank(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// SessionFilter selects sessions to list.
type SessionFilter struct {
	CardID, CampaignID, Status string
	Limit                      int
}

// Sessions lists admin sessions, newest first.
func (s *Store) Sessions(ctx context.Context, f SessionFilter) ([]SessionRecord, error) {
	q := s.db.WithContext(ctx).Table("scp81_sessions").Select(`id::text AS id, campaign_id::text AS campaign_id, card_id::text AS card_id,
		trigger_msg_id::text AS trigger_msg_id, attempt, status, kvn, kid, cipher, tls_version, peer, max_fragment, agent_id, resumes, steps, error, created_at, finished_at`)
	if f.CardID != "" {
		q = q.Where("card_id = ?", f.CardID)
	}
	if f.CampaignID != "" {
		q = q.Where("campaign_id = ?", f.CampaignID)
	}
	if f.Status != "" {
		q = q.Where("status = ?", f.Status)
	}
	if f.Limit <= 0 || f.Limit > 500 {
		f.Limit = 100
	}
	var out []SessionRecord
	err := q.Order("created_at DESC").Limit(f.Limit).Scan(&out).Error
	return out, err
}
