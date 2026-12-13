package controlplane_test

import (
	"testing"

	"ota-platform/internal/controlplane"
	"ota-platform/internal/pipeline"
)

type fakeLink struct{}

func (fakeLink) Info() controlplane.SMSCLinkInfo {
	return controlplane.SMSCLinkInfo{Host: "smsc.test", Port: 2775, SystemID: "ota", Connections: 2, WindowSize: 10}
}
func (fakeLink) ActiveConnections() int { return 1 }
func (fakeLink) WindowInUse() int64     { return 3 }
func (fakeLink) WindowCapacity() int64  { return 20 }

func TestSMSCLink(t *testing.T) {
	e := newEnv(t)
	gate := pipeline.NewLinkGate()
	e.api.SetSMSCLink(fakeLink{}, gate, func() int64 { return 7 })
	before := e.count("SELECT COALESCE(max(id), 0) FROM audit_events")

	v := e.must(200, "GET", "/api/v1/smsc/link", nil).data()
	if v["state"] != "partly_bound" || v["sending"] != true || v["window_in_use"] != float64(3) || v["queue_depth"] != float64(7) || v["host"] != "smsc.test" {
		t.Fatalf("link: %v", v)
	}
	if _, ok := v["password"]; ok {
		t.Fatal("the password is shown")
	}

	viewer := e.must(201, "POST", "/api/v1/keys", map[string]any{"name": "v", "role": "viewer"}).data()["key"].(string)
	if r := e.request("PUT", "/api/v1/smsc/link", viewer, map[string]any{"sending": false}); r.Status != 403 {
		t.Fatalf("viewer switch: %d", r.Status)
	}
	if r := e.admin("PUT", "/api/v1/smsc/link", map[string]any{"reason": "x"}); r.Status != 400 {
		t.Fatalf("no sending: %d", r.Status)
	}
	v = e.must(200, "PUT", "/api/v1/smsc/link", map[string]any{"sending": false, "reason": "SMSC maintenance"}).data()
	if v["sending"] != false || v["reason"] != "SMSC maintenance" || v["changed_by"] != "key:bootstrap" || !gate.Off() {
		t.Fatalf("switched off: %v (gate off %v)", v, gate.Off())
	}
	e.must(200, "PUT", "/api/v1/smsc/link", map[string]any{"sending": true})
	if gate.Off() {
		t.Fatal("gate still closed")
	}
	if n := e.count("SELECT count(*) FROM audit_events WHERE action = 'smsc_link.switch' AND outcome = 'ok' AND id > ?", before); n != 2 {
		t.Fatalf("audit events: %d", n)
	}
}
