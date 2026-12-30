package migrate_test

import (
	"testing"
	"time"

	"github.com/google/uuid"

	migrations "ota-platform/db/migrations"
	"ota-platform/internal/cardgroup"
	"ota-platform/internal/msgid"
	"ota-platform/internal/testdb"
)

// Migration 016 converts the messages and card states of a lab: nothing is
// lost, and everything that named a message names its new id.
func TestEventsAndStates(t *testing.T) {
	db := testdb.Through(t, "015_card_status_names.up.sql")
	exec := func(sql string, args ...any) {
		t.Helper()
		if err := db.Exec(sql, args...).Error; err != nil {
			t.Fatal(err)
		}
	}
	profile, card, camp := uuid.New(), uuid.New(), uuid.New()
	first, second, mo, unsent := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	start := time.Now().Add(-48 * time.Hour).Truncate(time.Microsecond)
	at := func(s int) time.Time { return start.Add(time.Duration(s) * time.Second) }
	exec(`INSERT INTO profiles (id, name) VALUES (?, 'p')`, profile)
	exec(`INSERT INTO cards (id, iccid, imsi, msisdn, profile_id) VALUES (?, '8999', '00101', '3160', ?)`, card, profile)
	exec(`INSERT INTO campaigns (id, name, status, started_at) VALUES (?, 'c', 'running', ?)`, camp, at(1))
	exec(`INSERT INTO campaign_targets (campaign_id, card_id) VALUES (?, ?)`, camp, card)
	message := `INSERT INTO message_history (id, campaign_id, card_id, direction, status, smpp_message_id, dlr_status, error_code, mt_id, mo_id,
		por, serving_node, msisdn, raw_payload, created_at, updated_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?::jsonb, ?, '3160', '\x01', ?, ?)`
	exec(message, first, camp, card, "MT", "timeout", "s1", nil, "no answer", nil, nil, nil, nil, at(2), at(30))
	exec(message, second, camp, card, "MT", "processed", "s2", "DELIVRD", "", nil, mo, `{"last_sw":"9000"}`, "3197", at(31), at(33))
	exec(message, mo, camp, card, "MO", "received", nil, nil, nil, second, nil, `{"last_sw":"9000"}`, nil, at(32), at(32))
	exec(message, unsent, nil, card, "MT", "sent", nil, nil, nil, nil, nil, nil, nil, at(40), at(40))
	state := `INSERT INTO card_execution_states (card_id, campaign_id, status, current_step, last_msg_id, transition_seq, updated_at, counter, may_have_run)
		VALUES (?, ?, ?, 1, ?, ?, ?, 9, ?)`
	exec(state, card, camp, "pending", nil, 0, at(0), "")
	exec(state, card, camp, "awaiting_dlr", first, 1, at(2), "")
	exec(state, card, camp, "awaiting_dlr", second, 2, at(31), first.String())

	b, err := migrations.Files.ReadFile("016_events_and_states.up.sql")
	if err != nil {
		t.Fatal(err)
	}
	exec(string(b))

	var msgs []struct {
		ID            uuid.UUID
		SentAt        time.Time
		UpdatedAt     time.Time
		Direction     string
		Status        string
		ErrorCode     *string
		SMPPMessageID *string    `gorm:"column:smpp_message_id"`
		DLRStatus     *string    `gorm:"column:dlr_status"`
		MTID          *uuid.UUID `gorm:"column:mt_id"`
		MOID          *uuid.UUID `gorm:"column:mo_id"`
		PoR           *string    `gorm:"column:por"`
		ServingNode   *string
	}
	if err := db.Raw(`SELECT * FROM messages ORDER BY sent_at`).Scan(&msgs).Error; err != nil {
		t.Fatal(err)
	}
	if len(msgs) != 4 {
		t.Fatalf("%d messages, want 4", len(msgs))
	}
	m1, m2, answer, last := msgs[0], msgs[1], msgs[2], msgs[3]
	for i, s := range []int{2, 31, 32, 40} {
		if !msgs[i].SentAt.Equal(at(s).Truncate(time.Millisecond)) || !msgid.Time(msgs[i].ID).Equal(msgs[i].SentAt) {
			t.Fatalf("message %d: time %v, in the id %v, want %v", i, msgs[i].SentAt, msgid.Time(msgs[i].ID), at(s))
		}
	}
	if m1.Status != "timeout" || *m1.ErrorCode != "no answer" || *m1.SMPPMessageID != "s1" || !m1.UpdatedAt.Equal(at(30)) {
		t.Fatalf("first: %+v", m1)
	}
	if m2.Status != "processed" || *m2.DLRStatus != "DELIVRD" || *m2.SMPPMessageID != "s2" || *m2.MOID != answer.ID || m2.PoR == nil || *m2.ServingNode != "3197" {
		t.Fatalf("second: %+v", m2)
	}
	if answer.Direction != "MO" || answer.Status != "received" || *answer.MTID != m2.ID || answer.PoR == nil {
		t.Fatalf("answer: %+v", answer)
	}
	if last.Status != "sent" || last.SMPPMessageID != nil {
		t.Fatalf("not sent: %+v", last)
	}
	var latest struct {
		CardGroup     int16
		LastMsgID     uuid.UUID
		MayHaveRun    string
		TransitionSeq int64
		Counter       int64
	}
	if err := db.Raw(`SELECT * FROM campaign_cards(?, ?)`, camp, at(-3600)).Scan(&latest).Error; err != nil {
		t.Fatal(err)
	}
	if latest.TransitionSeq != 2 || latest.LastMsgID != m2.ID || latest.MayHaveRun != m1.ID.String() || latest.Counter != 9 ||
		latest.CardGroup != cardgroup.Of(card) {
		t.Fatalf("latest state: %+v", latest)
	}
	var states int64
	db.Raw(`SELECT count(*) FROM card_states`).Scan(&states)
	if states != 3 {
		t.Fatalf("%d states, want 3", states)
	}
}
