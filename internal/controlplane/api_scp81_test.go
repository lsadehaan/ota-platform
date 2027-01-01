package controlplane_test

import (
	"context"
	"net/http"
	"net/netip"
	"strings"
	"testing"

	"go.uber.org/zap"

	"ota-platform/internal/controlplane"
	"ota-platform/internal/derive"
	"ota-platform/internal/keystore"
	"ota-platform/internal/pgstore"
	"ota-platform/internal/scp81"
)

func newSCP81Env(t *testing.T) *env {
	t.Helper()
	e := newEnv(t)
	log := zap.NewNop()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	hub := controlplane.NewWSHub(log)
	go hub.Run(ctx)
	qs := pgstore.NewQueryStore(e.db)
	ks := keystore.NewStore(e.db, testWrapper(t), nil)
	cfg := &scp81.Config{SocketDir: t.TempDir(), AdminPath: "/scp81/admin", BearerType: 3, BufferSize: 1400,
		Endpoint: scp81.Endpoint{IP: netip.MustParseAddr("192.0.2.10"), Port: 8443, Host: "ras.lab"}}
	svc81 := derive.NewService(e.db, ks, nil, log)
	m := scp81.NewManager(cfg, e.db, ks, keystore.NewSoftwarePSKStore(ks, svc81, log), nil, log)
	svc := controlplane.NewCampaignService(e.db, noEngine{}, qs, hub, log)
	api, err := controlplane.NewAPI(e.db, svc, qs, ks, pgstore.NewCardCounterReader(e.db, log), hub, log)
	if err != nil {
		t.Fatal(err)
	}
	api.SetSCP81(m)
	api.SetDerivation(svc81)
	e.svc, e.router = svc, api.SetupRouter()
	return e
}

func TestSCP81API(t *testing.T) {
	e := newSCP81Env(t)
	if st := e.must(200, "GET", "/api/v1/scp81", nil).data(); st["enabled"] != true || st["connect_ip"] != "192.0.2.10" {
		t.Fatalf("status %v", st)
	}
	f := e.fixture("scp81", 2)
	id := f.cardIDs[0]
	ident := strings.Repeat("a5", 74)
	bad := map[string]any{"sd_aid": "a000000151000000", "identity_format": "opaque", "opaque_identity": strings.Repeat("00", 256), "kvn": 64}
	if r := e.admin("PUT", "/api/v1/cards/"+id+"/scp81", bad); r.Status != http.StatusUnprocessableEntity {
		t.Fatalf("256-byte identity: %d", r.Status)
	}
	bad["opaque_identity"], bad["connect_ip"], bad["connect_port"] = ident, "ras.example", 443
	if r := e.admin("PUT", "/api/v1/cards/"+id+"/scp81", bad); r.Status != http.StatusUnprocessableEntity || !strings.Contains(r.errText(), "DNS") {
		t.Fatalf("hostname endpoint: %d %s", r.Status, r.Raw)
	}
	bad["psk_source"], bad["psk_method"], bad["psk_master_keys"], bad["connect_ip"] = "derived", "nope", []string{"m1"}, ""
	if r := e.admin("PUT", "/api/v1/cards/"+id+"/scp81", bad); r.Status != http.StatusUnprocessableEntity || !strings.Contains(r.errText(), "no derivation method") {
		t.Fatalf("unknown method: %d %s", r.Status, r.Raw)
	}
	ok := map[string]any{"sd_aid": "a000000151000000", "identity_format": "opaque", "opaque_identity": ident, "kvn": 64}
	v := e.must(200, "PUT", "/api/v1/cards/"+id+"/scp81", ok).data()
	if v["opaque_identity"] != ident || v["endpoint_source"] != "deployment" || v["connect_ip"] != "192.0.2.10" || v["psk_source"] != "stored" {
		t.Fatalf("settings %v", v)
	}
	if r := e.admin("PUT", "/api/v1/cards/"+f.cardIDs[1]+"/scp81", ok); r.Status != http.StatusConflict {
		t.Fatalf("identity reuse: %d %s", r.Status, r.Raw)
	}

	// Group endpoint overrides the deployment's.
	g := e.must(201, "POST", "/api/v1/card-groups", map[string]any{"name": "relay"}).data()["id"].(string)
	e.must(200, "POST", "/api/v1/card-groups/"+g+"/members", map[string]any{"card_ids": []string{id}})
	e.must(200, "PUT", "/api/v1/card-groups/"+g+"/scp81-endpoint", map[string]any{"connect_ip": "10.8.0.1", "connect_port": 4443})
	if v := e.must(200, "GET", "/api/v1/cards/"+id+"/scp81", nil).data(); v["connect_ip"] != "10.8.0.1" || v["endpoint_source"] != "group" {
		t.Fatalf("group endpoint %v", v)
	}

	found := false
	for _, tp := range e.must(200, "GET", "/api/v1/templates", nil).list() {
		found = found || tp.(map[string]any)["id"] == "scp81_rfm_read_file"
	}
	if !found {
		t.Fatal("SCP81 templates not listed")
	}
	camp := map[string]any{"name": "scp81 read", "application_id": f.appID, "card_ids": []string{id},
		"template": map[string]any{"id": "scp81_rfm_read_file", "params": map[string]any{"fid": "6f07", "length": 9, "rfm_aid": "a0000000871002ff33ff018900000100"}}}
	c := e.must(201, "POST", "/api/v1/campaigns", camp).data()
	tp, _ := c["template_params"].(map[string]any)
	if c["campaign_type"] != "scp81" || tp["scp81"] == nil {
		t.Fatalf("campaign %v", c)
	}
	camp["card_ids"] = []string{f.cardIDs[1]}
	if r := e.admin("POST", "/api/v1/campaigns", camp); r.Status != http.StatusUnprocessableEntity || !strings.Contains(r.errText(), "SCP81 settings") {
		t.Fatalf("card without settings: %d %s", r.Status, r.Raw)
	}
	if s := e.must(200, "GET", "/api/v1/scp81/sessions?card_id="+id, nil).list(); len(s) != 0 {
		t.Fatalf("sessions %v", s)
	}
	// A session shows its card's ICCID and its campaign's name.
	e.exec(`INSERT INTO scp81_sessions (campaign_id, card_id, status, cipher) VALUES (?, ?, 'completed', 'TLS_PSK_WITH_AES_128_CBC_SHA256')`, c["id"], id)
	s := e.must(200, "GET", "/api/v1/scp81/sessions?status=completed&limit=10", nil).list()
	if len(s) != 1 || s[0].(map[string]any)["campaign_name"] != "scp81 read" || s[0].(map[string]any)["iccid"] == "" {
		t.Fatalf("session view %v", s)
	}
	if r := e.admin("GET", "/api/v1/scp81/sessions?limit=0", nil); r.Status != http.StatusBadRequest {
		t.Fatalf("limit 0: %d", r.Status)
	}
}

// A deployment without SCP81 answers 409 on its endpoints and hides its templates.
func TestSCP81Disabled(t *testing.T) {
	e := newEnv(t)
	f := e.fixture("noscp", 1)
	if r := e.admin("PUT", "/api/v1/cards/"+f.cardIDs[0]+"/scp81", map[string]any{}); r.Status != http.StatusConflict {
		t.Fatalf("%d", r.Status)
	}
	for _, tp := range e.must(200, "GET", "/api/v1/templates", nil).list() {
		if strings.HasPrefix(tp.(map[string]any)["id"].(string), "scp81_") {
			t.Fatal("SCP81 template listed while disabled")
		}
	}
}
