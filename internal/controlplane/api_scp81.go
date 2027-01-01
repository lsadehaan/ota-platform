package controlplane

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/netip"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"

	"ota-platform/internal/db"
	"ota-platform/internal/keystore"
	"ota-platform/internal/scp81"
	pscp81 "ota-platform/pkg/scp81"
)

// SetSCP81 enables the SCP81 endpoints, templates and campaign type.
func (a *API) SetSCP81(m *scp81.Manager) { a.scp81 = m }

func (a *API) scp81Enabled() error {
	if a.scp81 == nil {
		return errConflict("SCP81 is not enabled on this engine (SCP81_SOCKET_DIR is not set).")
	}
	return nil
}

type scp81StatusView struct {
	Enabled   bool     `json:"enabled"`
	AdminPath string   `json:"admin_path,omitempty"`
	ConnectIP string   `json:"connect_ip,omitempty"`
	Port      int      `json:"connect_port,omitempty"`
	HTTPHost  string   `json:"http_host,omitempty"`
	RFMAID    string   `json:"rfm_aid,omitempty"`
	Methods   []string `json:"psk_methods"` // with an active version
}

func (a *API) getSCP81(c *gin.Context) {
	v := scp81StatusView{Methods: []string{}}
	if err := a.db.WithContext(c.Request.Context()).Raw(
		`SELECT name FROM derivation_methods WHERE active_version IS NOT NULL ORDER BY name`).Scan(&v.Methods).Error; err != nil {
		a.fail(c, err)
		return
	}
	if a.scp81 != nil {
		cfg := a.scp81.Config()
		v.Enabled, v.AdminPath, v.HTTPHost, v.RFMAID = true, cfg.AdminPath, cfg.Endpoint.Host, hex.EncodeToString(cfg.RFMAID)
		if cfg.Endpoint.IP.IsValid() {
			v.ConnectIP, v.Port = cfg.Endpoint.IP.String(), int(cfg.Endpoint.Port)
		}
	}
	single(c, http.StatusOK, v)
}

// scp81CardView is a card's SCP81 settings and the trigger endpoint in force.
type scp81CardView struct {
	SDAID          string   `json:"sd_aid"`
	EID            string   `json:"eid,omitempty"`
	IdentityFormat string   `json:"identity_format"`
	OpaqueIdentity string   `json:"opaque_identity,omitempty"`
	KVN            int      `json:"kvn"`
	PSKKID         int      `json:"psk_kid"`
	PSKSource      string   `json:"psk_source"`
	PSKMethod      string   `json:"psk_method,omitempty"`
	PSKMasterKeys  []string `json:"psk_master_keys,omitempty"`
	ConnectIP      *string  `json:"connect_ip"`
	ConnectPort    *int     `json:"connect_port"`
	HTTPHost       string   `json:"http_host,omitempty"`
	EndpointSource string   `json:"endpoint_source"` // card, group or deployment
}

func (a *API) getCardSCP81(c *gin.Context) {
	if err := a.scp81Enabled(); err != nil {
		a.fail(c, err)
		return
	}
	id, err := pathUUID(c, "id")
	if err != nil {
		a.fail(c, err)
		return
	}
	ctx := c.Request.Context()
	if _, err := a.loadCard(ctx, id); err != nil {
		a.fail(c, err)
		return
	}
	cfg, err := a.scp81.Store().CardConfig(ctx, id.String())
	if errors.Is(err, scp81.ErrNotConfigured) {
		a.fail(c, errNotFound("The card has no SCP81 settings."))
		return
	}
	if err != nil {
		a.fail(c, err)
		return
	}
	single(c, http.StatusOK, a.scp81CardView(cfg))
}

func (a *API) scp81CardView(cfg *scp81.CardConfig) scp81CardView {
	v := scp81CardView{SDAID: hex.EncodeToString(cfg.SDAID), EID: cfg.EID, IdentityFormat: cfg.IdentityFormat,
		OpaqueIdentity: hex.EncodeToString(cfg.OpaqueIdentity), KVN: int(cfg.KVN), PSKKID: int(cfg.PSKKID),
		PSKSource: cfg.PSKSource, PSKMethod: cfg.PSKMethod, PSKMasterKeys: cfg.PSKMasterKeys,
		HTTPHost: cfg.Endpoint.Host, EndpointSource: cfg.Source}
	ep := cfg.Endpoint
	if !ep.IP.IsValid() {
		def := a.scp81.Config().Endpoint
		ep.IP, ep.Port = def.IP, def.Port
		if v.HTTPHost == "" {
			v.HTTPHost = def.Host
		}
	}
	if v.EndpointSource == "" {
		v.EndpointSource = "deployment"
	}
	if ep.IP.IsValid() {
		ip, port := ep.IP.String(), int(ep.Port)
		v.ConnectIP, v.ConnectPort = &ip, &port
	}
	return v
}

type scp81CardRequest struct {
	SDAID          string   `json:"sd_aid"`
	EID            string   `json:"eid"`
	IdentityFormat string   `json:"identity_format"`
	OpaqueIdentity string   `json:"opaque_identity"`
	KVN            int      `json:"kvn"`
	PSKKID         *int     `json:"psk_kid"`
	PSKSource      string   `json:"psk_source"`
	PSKMethod      string   `json:"psk_method"`
	PSKMasterKeys  []string `json:"psk_master_keys"`
	ConnectIP      string   `json:"connect_ip"`
	ConnectPort    int      `json:"connect_port"`
	HTTPHost       string   `json:"http_host"`
}

// putCardSCP81 creates or replaces a card's SCP81 settings (admin: they
// decide which PSK identity reaches which card).
func (a *API) putCardSCP81(c *gin.Context) {
	if err := a.scp81Enabled(); err != nil {
		a.fail(c, err)
		return
	}
	id, err := pathUUID(c, "id")
	if err != nil {
		a.fail(c, err)
		return
	}
	var req scp81CardRequest
	if err := bindJSON(c, &req); err != nil {
		a.fail(c, err)
		return
	}
	ctx := c.Request.Context()
	if _, err := a.loadCard(ctx, id); err != nil {
		a.fail(c, err)
		return
	}
	in := scp81.CardSettings{EID: strings.TrimSpace(req.EID), IdentityFormat: req.IdentityFormat, HTTPHost: strings.TrimSpace(req.HTTPHost),
		PSKSource: req.PSKSource, PSKMethod: req.PSKMethod, PSKMasterKeys: req.PSKMasterKeys}
	if in.SDAID, err = parseHex(req.SDAID); err != nil || len(in.SDAID) < 5 || len(in.SDAID) > 16 {
		a.fail(c, errInvalid("sd_aid must be 5–16 bytes of hex (the Security Domain AID, e.g. a000000151000000)."))
		return
	}
	switch req.IdentityFormat {
	case pscp81.IdentityFormatSGP02:
		if _, err := pscp81.EIDFromDigits(in.EID); err != nil {
			a.fail(c, errInvalid("An sgp02 identity needs the card's 32-digit EID."))
			return
		}
	case pscp81.IdentityFormatOpaque:
		if in.OpaqueIdentity, err = parseHex(req.OpaqueIdentity); err != nil || len(in.OpaqueIdentity) == 0 || len(in.OpaqueIdentity) > 255 {
			a.fail(c, errInvalid("opaque_identity must be 1–255 bytes of hex: the exact PSK identity the card sends."))
			return
		}
	default:
		a.fail(c, errInvalid("identity_format must be sgp02 or opaque."))
		return
	}
	if req.KVN < 1 || req.KVN > 127 {
		a.fail(c, errInvalid("kvn must be 1–127 (the key version of the PSK key set)."))
		return
	}
	in.KVN, in.PSKKID = byte(req.KVN), 1
	if req.PSKKID != nil {
		if *req.PSKKID < 1 || *req.PSKKID > 126 {
			a.fail(c, errInvalid("psk_kid must be 1–126 (the DEK is psk_kid + 1)."))
			return
		}
		in.PSKKID = byte(*req.PSKKID)
	}
	if req.PSKSource != keystore.PSKDerived && (req.PSKMethod != "" || len(req.PSKMasterKeys) > 0) {
		a.fail(c, errInvalid("psk_method and psk_master_keys need psk_source derived."))
		return
	}
	if req.ConnectIP != "" {
		ip, err := netip.ParseAddr(req.ConnectIP)
		if err != nil || !ip.Is4() {
			a.fail(c, errInvalid("connect_ip must be an IPv4 address (a hostname needs the Amendment B v1.2 DNS tags, not supported)."))
			return
		}
		if req.ConnectPort < 1 || req.ConnectPort > 65535 {
			a.fail(c, errInvalid("connect_port must be 1–65535 with connect_ip."))
			return
		}
		in.ConnectIP, in.ConnectPort = ip, uint16(req.ConnectPort)
	}
	if err := a.scp81.Store().PutCardSettings(ctx, id.String(), in); err != nil {
		if strings.Contains(err.Error(), "already belongs to card") {
			a.fail(c, errConflict("This PSK identity is already used by another card."))
			return
		}
		a.fail(c, errInvalid("%s", strings.TrimPrefix(err.Error(), "scp81: ")))
		return
	}
	cfg, err := a.scp81.Store().CardConfig(ctx, id.String())
	if err != nil {
		a.fail(c, err)
		return
	}
	single(c, http.StatusOK, a.scp81CardView(cfg))
}

type scp81EndpointRequest struct {
	ConnectIP   string `json:"connect_ip"`
	ConnectPort int    `json:"connect_port"`
	HTTPHost    string `json:"http_host"`
}

// putGroupSCP81Endpoint sets the trigger endpoint of a card group's cards.
func (a *API) putGroupSCP81Endpoint(c *gin.Context) {
	if err := a.scp81Enabled(); err != nil {
		a.fail(c, err)
		return
	}
	id, err := pathUUID(c, "id")
	if err != nil {
		a.fail(c, err)
		return
	}
	var req scp81EndpointRequest
	if err := bindJSON(c, &req); err != nil {
		a.fail(c, err)
		return
	}
	ip, err := netip.ParseAddr(req.ConnectIP)
	if err != nil || !ip.Is4() || req.ConnectPort < 1 || req.ConnectPort > 65535 {
		a.fail(c, errInvalid("connect_ip must be an IPv4 address and connect_port 1–65535."))
		return
	}
	ctx := c.Request.Context()
	if err := a.requireGroup(ctx, id); err != nil {
		a.fail(c, err)
		return
	}
	e := scp81.Endpoint{IP: ip, Port: uint16(req.ConnectPort), Host: strings.TrimSpace(req.HTTPHost)}
	if err := a.scp81.Store().PutGroupEndpoint(ctx, id.String(), e); err != nil {
		a.fail(c, err)
		return
	}
	single(c, http.StatusOK, gin.H{"card_group_id": id, "connect_ip": ip.String(), "connect_port": req.ConnectPort, "http_host": e.Host})
}

func (a *API) deleteGroupSCP81Endpoint(c *gin.Context) {
	if err := a.scp81Enabled(); err != nil {
		a.fail(c, err)
		return
	}
	id, err := pathUUID(c, "id")
	if err != nil {
		a.fail(c, err)
		return
	}
	if err := a.scp81.Store().PutGroupEndpoint(c.Request.Context(), id.String(), scp81.Endpoint{}); err != nil {
		a.fail(c, err)
		return
	}
	single(c, http.StatusOK, gin.H{"id": id})
}

func (a *API) requireGroup(ctx context.Context, id uuid.UUID) error {
	var n int64
	if err := a.db.WithContext(ctx).Model(&db.CardGroup{}).Where("id = ?", id).Count(&n).Error; err != nil {
		return err
	}
	if n == 0 {
		return errNotFound("No card group with this ID.")
	}
	return nil
}

// listSCP81Sessions lists admin sessions, newest first (card_id,
// campaign_id, status filters; at most 500).
func (a *API) listSCP81Sessions(c *gin.Context) {
	if err := a.scp81Enabled(); err != nil {
		a.fail(c, err)
		return
	}
	f := scp81.SessionFilter{Status: c.Query("status"), Limit: 100}
	for _, q := range []struct {
		name string
		dst  *string
	}{{"card_id", &f.CardID}, {"campaign_id", &f.CampaignID}} {
		if v := c.Query(q.name); v != "" {
			if _, err := uuid.Parse(v); err != nil {
				a.fail(c, errBadRequest("%s is not a valid ID.", q.name))
				return
			}
			*q.dst = v
		}
	}
	if v := c.Query("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 500 {
			a.fail(c, errBadRequest("limit must be 1–500."))
			return
		}
		f.Limit = n
	}
	ctx := c.Request.Context()
	recs, err := a.scp81.Store().Sessions(ctx, f)
	if err != nil {
		a.fail(c, err)
		return
	}
	out, err := a.scp81SessionViews(ctx, recs)
	if err != nil {
		a.fail(c, err)
		return
	}
	single(c, http.StatusOK, out)
}

// scp81SessionView is a session with the card's ICCID and the campaign's
// name.
type scp81SessionView struct {
	scp81.SessionRecord
	ICCID        string  `json:"iccid"`
	CampaignName *string `json:"campaign_name"`
}

func (a *API) scp81SessionViews(ctx context.Context, recs []scp81.SessionRecord) ([]scp81SessionView, error) {
	cards, camps := map[string]bool{}, map[string]bool{}
	for _, r := range recs {
		cards[r.CardID] = true
		if r.CampaignID != nil {
			camps[*r.CampaignID] = true
		}
	}
	type pair struct{ ID, Name string }
	names := func(table, col string, ids map[string]bool) (map[string]string, error) {
		out := map[string]string{}
		if len(ids) == 0 {
			return out, nil
		}
		list := make([]string, 0, len(ids))
		for id := range ids {
			list = append(list, id)
		}
		var rows []pair
		if err := a.db.WithContext(ctx).Table(table).Select("id::text AS id, "+col+" AS name").Where("id::text IN ?", list).Scan(&rows).Error; err != nil {
			return nil, err
		}
		for _, r := range rows {
			out[r.ID] = r.Name
		}
		return out, nil
	}
	iccids, err := names("cards", "iccid", cards)
	if err != nil {
		return nil, err
	}
	campNames, err := names("campaigns", "name", camps)
	if err != nil {
		return nil, err
	}
	out := make([]scp81SessionView, len(recs))
	for i, r := range recs {
		out[i] = scp81SessionView{SessionRecord: r, ICCID: iccids[r.CardID]}
		if r.CampaignID != nil {
			if n, ok := campNames[*r.CampaignID]; ok {
				out[i].CampaignName = &n
			}
		}
	}
	return out, nil
}

// scp81Campaign builds an SCP81 campaign: one command to the trigger
// application (its SCP80 keys secure the trigger SMS; the secured data is
// the trigger built per card at send time) and the session plan in
// template_params.scp81.
func (a *API) scp81Campaign(camp *db.Campaign, app db.Application, id string, params map[string]any) ([]db.CampaignCommand, error) {
	if err := a.scp81Enabled(); err != nil {
		return nil, err
	}
	plan, summary, err := scp81.BuildPlan(id, params, a.scp81.Config().RFMAID)
	if err != nil {
		return nil, errInvalid("%s", strings.TrimPrefix(err.Error(), "scp81: "))
	}
	raw, err := json.Marshal(map[string]any{"params": params, "scp81": plan})
	if err != nil {
		return nil, err
	}
	tid := id
	camp.CampaignType, camp.TemplateID, camp.TemplateParams, camp.Summary = "scp81", &tid, raw, summary
	return []db.CampaignCommand{{ID: uuid.New(), Sequence: 1, ApplicationID: app.ID, Script: []byte{}, ExpectResponse: false}}, nil
}

// checkSCP81Targets refuses an SCP81 campaign whose cards lack SCP81 settings.
func checkSCP81Targets(ctx context.Context, tx *gorm.DB, campaignID uuid.UUID) error {
	var iccids []string
	if err := tx.WithContext(ctx).Raw(`SELECT c.iccid FROM campaign_targets t JOIN cards c ON c.id = t.card_id
		LEFT JOIN scp81_cards s ON s.card_id = t.card_id WHERE t.campaign_id = ? AND s.card_id IS NULL ORDER BY c.iccid LIMIT 3`,
		campaignID).Scan(&iccids).Error; err != nil {
		return err
	}
	if len(iccids) > 0 {
		return errInvalid("Card %s has no SCP81 settings (PUT /cards/:id/scp81).", iccids[0])
	}
	return nil
}
