package controlplane_test

import (
	"fmt"
	"testing"
)

func TestCardGroupByRule(t *testing.T) {
	e := newEnv(t)
	f := e.fixture("rule", 4) // ICCIDs 89882000000000004000..4003
	from, to := fmt.Sprintf("89882%014d", 4001), fmt.Sprintf("89882%014d", 4002)

	for _, bad := range []map[string]any{
		{},
		{"iccid_from": "12a"},
		{"iccid_from": to, "iccid_to": from},
		{"iccid_from": "123", "iccid_to": "1234"},
		{"profile_id": "x"},
	} {
		if r := e.admin("POST", "/api/v1/card-groups", map[string]any{"name": "bad", "rule": bad}); r.Status != 422 {
			t.Fatalf("rule %v: %d", bad, r.Status)
		}
	}
	g := e.must(201, "POST", "/api/v1/card-groups", map[string]any{
		"name": "range", "rule": map[string]any{"iccid_from": from, "iccid_to": to, "profile_id": f.profileID},
	}).data()
	if g["member_count"] != float64(2) || g["rule"].(map[string]any)["iccid_from"] != from {
		t.Fatalf("rule group: %v", g)
	}
	id := g["id"].(string)
	if r := e.admin("POST", "/api/v1/card-groups/"+id+"/members", map[string]any{"card_ids": f.cardIDs[:1]}); r.Status != 409 {
		t.Fatalf("add members to a rule group: %d", r.Status)
	}
	detail := e.must(200, "GET", "/api/v1/card-groups/"+id, nil).data()
	if len(detail["members"].([]any)) != 2 {
		t.Fatalf("members: %v", detail["members"])
	}

	// A new matching card joins the group; the campaign takes the cards that match then.
	e.must(201, "POST", "/api/v1/cards", e.cardBody(f.profileID, 3, "rule2")) // 89882...5003: outside the range
	e.must(200, "PUT", "/api/v1/card-groups/"+id, map[string]any{"rule": map[string]any{"imsi_prefix": "00101", "profile_id": f.profileID}})
	camp := e.must(201, "POST", "/api/v1/campaigns", map[string]any{
		"name": "by rule", "commands": []any{map[string]any{"application_id": f.appID, "script_hex": "00b0000001"}},
		"card_group_id": id,
	}).data()
	if n := e.count("SELECT count(*) FROM campaign_targets WHERE campaign_id = ?", camp["id"]); n != 5 {
		t.Fatalf("campaign targets: %d, want 5", n)
	}

	// A list group cannot be turned into a rule group.
	list := e.must(201, "POST", "/api/v1/card-groups", map[string]any{"name": "list"}).data()
	if r := e.admin("PUT", "/api/v1/card-groups/"+list["id"].(string), map[string]any{"rule": map[string]any{"imsi_prefix": "1"}}); r.Status != 409 {
		t.Fatalf("rule on a list group: %d", r.Status)
	}
}
