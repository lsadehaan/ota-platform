package controlplane_test

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"ota-platform/internal/msgid"
	"ota-platform/internal/testdb"
)

// Every read of the API is bounded in time: with 40 days of history it reads
// only the days of the campaign, the card or the message it is about.
func TestAPIReadsAreBounded(t *testing.T) {
	database := testdb.DB(t)
	rec := testdb.NewRecorder()
	e := newEnvOn(t, database.Session(&gorm.Session{Logger: rec}))
	f := e.fixture("bounded", 2)
	// The first card has the history, the second one has only this campaign.
	other, card, old, camp, msg := f.cardIDs[0], f.cardIDs[1], uuid.NewString(), uuid.NewString(), msgid.New()
	e.exec(`UPDATE cards SET created_at = now() - INTERVAL '50 days' WHERE id = ?`, other)
	e.exec(`INSERT INTO campaigns (id, name, status, created_at, started_at) VALUES
		(?, 'old', 'completed', now() - INTERVAL '41 days', now() - INTERVAL '41 days'), (?, 'new', 'running', now(), now())`, old, camp)
	e.exec(`INSERT INTO campaign_targets (campaign_id, card_id) VALUES (?, ?), (?, ?), (?, ?)`, old, other, camp, other, camp, card)
	testdb.History(t, database, old, other, 40)
	for _, c := range []string{other, card} {
		e.exec(`INSERT INTO card_states (campaign_id, card_group, card_id, transition_seq, updated_at, status, counter)
			VALUES (?, card_group(?), ?, 1, now(), 'awaiting_dlr', 1)`, camp, c, c)
	}
	testdb.Totals(t, database, camp)
	e.exec(`INSERT INTO message_events (message_id, sent_at, event_at, event, card_id, campaign_id, direction, status)
		VALUES (?, message_time(?), now(), 0, ?, ?, 'MT', 'sent')`, msg, msg, other, camp)
	e.exec(`INSERT INTO message_events (message_id, sent_at, event_at, event, card_id, campaign_id, por)
		VALUES (?, message_time(?), now(), 4, ?, ?, '{"tar": "B00011", "counter": "0000000001", "status_code": 2, "status_text": "CNTR low"}')`,
		msg, msg, other, camp)

	const (
		day = 2  // today and yesterday: the start less an hour
		all = 31 // lists over all messages stop at 30 days
	)
	for _, q := range []struct {
		path string
		days int
	}{
		{"cards", day}, {"cards?q=8988&page_size=1", day}, {"cards/" + other, day}, {"cards/export", day},
		{"cards/" + other + "/counters", day}, {"cards/" + other + "/messages?page_size=1", 42 /* counts all messages of the card */}, {"cards/" + card + "/messages", day},
		{"campaigns", day}, {"campaigns/" + camp, day}, {"campaigns/" + camp + "/cards", day}, {"campaigns/" + camp + "/cards?status=awaiting_dlr", day},
		{"campaigns/" + camp + "/results.csv", day},
		{"dashboard/kpis", day}, {"dashboard/activity", all}, {"dashboard/sms-throughput", day},
		{"monitoring/messages", all}, {"monitoring/messages?campaign_id=" + camp, day}, {"monitoring/messages/" + msg, 1},
		{"monitoring/errors", all}, {"debug/card/" + other, day}, {"debug/campaign/" + camp, day}, {"debug/stuck", day},
	} {
		t.Run(strings.NewReplacer(camp, "campaign", other, "card", card, "card2", msg, "message").Replace(q.path), func(t *testing.T) {
			rec.Take()
			e.must(200, "GET", "/api/v1/"+q.path, nil)
			read := slices.DeleteFunc(rec.Take(), func(s string) bool { return strings.Contains(s, "INSERT INTO \"audit") })
			if len(read) == 0 {
				t.Fatal("no statement recorded")
			}
			for _, sql := range read {
				testdb.Bounded(t, database, q.days, sql)
			}
		})
	}
	apps := e.must(200, "GET", "/api/v1/cards/"+other+"/counters", nil).list()
	if last, _ := apps[0].(map[string]any)["last_por"].(map[string]any); fmt.Sprint(last["counter"]) != "0000000001" {
		t.Errorf("last answer of the card: %v", apps)
	}
}
