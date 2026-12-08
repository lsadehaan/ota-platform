package scp81

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"time"

	"gorm.io/gorm"

	"ota-platform/pkg/globalplatform"
	"ota-platform/pkg/scp81"
)

// Store is the SCP81 data in PostgreSQL: card settings, key sets, identity
// map and session records. Key values are written here and read only by the
// software PSK provider; nothing here returns them.
type Store struct {
	db *gorm.DB
}

// NewStore creates a Store.
func NewStore(db *gorm.DB) *Store { return &Store{db: db} }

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
		KVN: byte(r.KVN), PSKKID: byte(r.PSKKID)}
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
		if err := tx.Exec(`
			INSERT INTO scp81_cards (card_id, sd_aid, eid, identity_format, opaque_identity, kvn, psk_kid, connect_ip, connect_port, http_host, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, now())
			ON CONFLICT (card_id) DO UPDATE SET sd_aid = EXCLUDED.sd_aid, eid = EXCLUDED.eid,
				identity_format = EXCLUDED.identity_format, opaque_identity = EXCLUDED.opaque_identity,
				kvn = EXCLUDED.kvn, psk_kid = EXCLUDED.psk_kid, connect_ip = EXCLUDED.connect_ip,
				connect_port = EXCLUDED.connect_port, http_host = EXCLUDED.http_host, updated_at = now()`,
			cardID, in.SDAID, eid, in.IdentityFormat, nilIfEmpty(in.OpaqueIdentity), int(in.KVN), int(in.PSKKID), ip, port, host).Error; err != nil {
			return fmt.Errorf("scp81: save card settings: %w", err)
		}
		return rebuildIdentities(ctx, tx, cardID)
	})
}

func nilIfEmpty(b []byte) any {
	if len(b) == 0 {
		return nil
	}
	return b
}

// KeyInput is one key of a key set, in clear.
type KeyInput struct {
	KID   byte
	Type  string // "psk_tls" or "aes"
	Value []byte
}

// KeyInfo describes a stored key; never its value.
type KeyInfo struct {
	KVN       int       `json:"kvn"`
	KID       int       `json:"kid"`
	Type      string    `json:"type"`
	Length    int       `json:"length"`
	KCV       string    `json:"kcv"`
	Status    string    `json:"status"`
	UpdatedAt time.Time `json:"updated_at"`
}

// KCV computes the key check value of a key (Amendment B 3.8 for PSKs,
// GPCS/SCP03 for AES keys).
func KCV(typ string, v []byte) ([]byte, error) {
	switch typ {
	case "psk_tls":
		if len(v) < 1 || len(v) > 64 {
			return nil, fmt.Errorf("a PSK has 1 to 64 bytes")
		}
		return globalplatform.KCVPSK(v), nil
	case "aes":
		if len(v) != 16 && len(v) != 32 {
			return nil, fmt.Errorf("an AES key has 16 or 32 bytes")
		}
		return globalplatform.KCVAES(v)
	}
	return nil, fmt.Errorf("key type must be psk_tls or aes")
}

// PutKeyset writes a key set (status active or pending) and rebuilds the
// card's identity map. Replacing an existing key set's keys is allowed.
func (s *Store) PutKeyset(ctx context.Context, cardID string, kvn byte, status string, keys []KeyInput) error {
	if status != "active" && status != "pending" {
		return fmt.Errorf("status must be active or pending")
	}
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`DELETE FROM card_keys WHERE card_id = ? AND kvn = ?`, cardID, int(kvn)).Error; err != nil {
			return err
		}
		for _, k := range keys {
			kcv, err := KCV(k.Type, k.Value)
			if err != nil {
				return fmt.Errorf("key %02X: %w", k.KID, err)
			}
			if err := tx.Exec(`INSERT INTO card_keys (card_id, kvn, kid, key_type, key_value, kcv, status) VALUES (?, ?, ?, ?, ?, ?, ?)`,
				cardID, int(kvn), int(k.KID), k.Type, k.Value, kcv, status).Error; err != nil {
				return fmt.Errorf("scp81: save key %02X: %w", k.KID, err)
			}
		}
		return rebuildIdentities(ctx, tx, cardID)
	})
}

// Keys lists a card's keys (KCVs, not values).
func (s *Store) Keys(ctx context.Context, cardID string) ([]KeyInfo, error) {
	var rows []struct {
		KVN       int `gorm:"column:kvn"`
		KID       int `gorm:"column:kid"`
		KeyType   string
		Length    int
		KCV       []byte `gorm:"column:kcv"`
		Status    string
		UpdatedAt time.Time
	}
	if err := s.db.WithContext(ctx).Raw(`
		SELECT kvn, kid, key_type, length(key_value) AS length, kcv, status, updated_at
		FROM card_keys WHERE card_id = ? ORDER BY kvn, kid`, cardID).Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]KeyInfo, len(rows))
	for i, r := range rows {
		out[i] = KeyInfo{KVN: r.KVN, KID: r.KID, Type: r.KeyType, Length: r.Length, KCV: hex.EncodeToString(r.KCV), Status: r.Status, UpdatedAt: r.UpdatedAt}
	}
	return out, nil
}

// PendingKeyset returns the clear keys of a pending key set, for PUT KEY.
// The caller zeroizes the values.
func (s *Store) PendingKeyset(ctx context.Context, cardID string, kvn byte) ([]KeyInput, error) {
	var rows []struct {
		KID      int `gorm:"column:kid"`
		KeyType  string
		KeyValue []byte
	}
	if err := s.db.WithContext(ctx).Raw(`
		SELECT kid, key_type, key_value FROM card_keys
		WHERE card_id = ? AND kvn = ? AND status = 'pending' ORDER BY kid`, cardID, int(kvn)).Scan(&rows).Error; err != nil {
		return nil, err
	}
	out := make([]KeyInput, len(rows))
	for i, r := range rows {
		out[i] = KeyInput{KID: byte(r.KID), Type: r.KeyType, Value: r.KeyValue}
	}
	return out, nil
}

// ActivateKeyset makes key set newKVN the card's active one after the card
// accepted it, and retires oldKVN.
func (s *Store) ActivateKeyset(ctx context.Context, cardID string, newKVN, oldKVN byte) error {
	return s.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		res := tx.Exec(`UPDATE card_keys SET status = 'active', updated_at = now() WHERE card_id = ? AND kvn = ? AND status = 'pending'`, cardID, int(newKVN))
		if res.Error != nil {
			return res.Error
		}
		if res.RowsAffected == 0 {
			return fmt.Errorf("scp81: no pending key set %02X", newKVN)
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
// part of the identity), opaque identities point at the active key set.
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
	if err := tx.Raw(`SELECT kvn, kid FROM card_keys WHERE card_id = ? AND key_type = 'psk_tls' AND status IN ('active', 'pending') AND kid = ?`,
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
		return nil, fmt.Errorf("scp81: campaign %s has no SCP81 plan", campaignID)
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
	KVN          *int            `json:"kvn"`
	KID          *int            `json:"kid"`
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

func (s *Store) insertSession(ctx context.Context, sess *session) error {
	ci := sess.info
	return s.db.WithContext(ctx).Exec(`
		INSERT INTO scp81_sessions (id, campaign_id, card_id, trigger_msg_id, attempt, status, kvn, kid, cipher, tls_version, peer, max_fragment, agent_id, created_at)
		VALUES (?, ?, ?, ?, ?, 'connected', ?, ?, ?, ?, ?, ?, ?, ?)`,
		sess.id, sess.p.campaignID, sess.p.cardID, nilIfBlank(sess.p.msgID), sess.p.attempt, int(ci.Ref.KVN), int(ci.Ref.KID),
		ci.Cipher, ci.Version, ci.Peer, ci.MFL, nilIfBlank(sess.agentID), sess.started).Error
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
