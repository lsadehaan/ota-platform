package pgstore

import (
	"bytes"
	"context"
	"encoding/hex"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"ota-platform/internal/db"
	"ota-platform/internal/execstate"
	"ota-platform/internal/executor"
	"ota-platform/internal/keystore"
	"ota-platform/internal/pipeline"
	"ota-platform/internal/testdb"
)

// These tests stop the engine between handing an SMS to the gateway and the
// moment the batched writer would have stored the card's state (a crash or
// kill -9), then start a new engine on the same database. A command must not
// go to the card a second time with a new counter: the new engine may only
// resend the same packet (same counter), or end the card unknown.

type crashKeys struct{}

func (crashKeys) GetKeys(_ context.Context, cardID string) (*keystore.CardKeyMaterial, error) {
	// Placeholder test keys (not any real card's).
	k, _ := hex.DecodeString("000102030405060708090a0b0c0d0e0f")
	return &keystore.CardKeyMaterial{Keysets: map[byte]*keystore.SCP80Keyset{3: {KIc: k, KID: k}}, KVN: 3, ProfileID: "p1", MSISDN: "msisdn-" + cardID}, nil
}

// sentSMS is an SMS handed to the gateway and what the database held for its
// card at that moment: what a restarted engine would find.
type sentSMS struct {
	packet    []byte
	counterDB int64
	statusDB  string
}

// crashSMS records each SMS with the card's stored state at hand-off.
type crashSMS struct {
	t    *testing.T
	db   *gorm.DB
	mu   sync.Mutex
	sent []sentSMS
}

func (p *crashSMS) Publish(_ context.Context, m interface{}) error {
	msg := m.(pipeline.SendSMSMessage)
	var row db.CardExecutionState
	err := p.db.Where("campaign_id = ? AND card_id = ?", msg.CampaignID, msg.CardID).
		Order("transition_seq DESC").First(&row).Error
	if err != nil {
		p.t.Errorf("read stored state: %v", err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.sent = append(p.sent, sentSMS{packet: msg.Parts[0].Payload, counterDB: row.Counter, statusDB: row.Status})
	return nil
}
func (p *crashSMS) Close() error { return nil }

type discard struct{}

func (discard) Publish(context.Context, interface{}) error { return nil }
func (discard) PublishDurable(context.Context, pipeline.MessageEvent) error {
	return nil
}
func (discard) Close() error { return nil }

// pushed keeps the events the engine queues for itself.
type pushed struct {
	mu  sync.Mutex
	evs []pipeline.CardEvent
}

func (q *pushed) Push(ev pipeline.CardEvent, _ time.Time) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.evs = append(q.evs, ev)
}

func (q *pushed) take() []pipeline.CardEvent {
	q.mu.Lock()
	defer q.mu.Unlock()
	evs := q.evs
	q.evs = nil
	return evs
}

// engine is the executor side of one ota-engine process on the test database.
type engine struct {
	w      *executor.CardWorker
	owner  *Owner
	events *pushed
	stop   context.CancelFunc
}

func startEngine(t *testing.T, database *gorm.DB, sms executor.Producer, log executor.MessageLog, campaignID, appID string) *engine {
	t.Helper()
	ctx := context.Background()
	owner := startOwner(t, database)
	coord := NewCoordinationStore(owner)
	script, _ := hex.DecodeString("00a4000c026f7b00b000000c")
	_ = coord.CacheCampaignCommands(ctx, campaignID, []execstate.CampaignCommandCache{{
		Sequence: 1, ApplicationID: appID, Script: script, ExpectResponse: true, TAR: []byte{0xb0, 0x00, 0x12},
		KIcAlgo: "AES", KIcMode: "AES_CBC", KIdAlgo: "AES", KIdMode: "AES_CMAC",
		CertMode: "CC", Ciphered: true, CounterMode: "COUNTER_MUST_BE_HIGHER",
		PORMode: "REPLY_ALWAYS", PORProtocol: "SMS_DELIVER_REPORT", PORCertMode: "NO_SECURITY",
	}})
	_ = coord.CacheCampaignParams(ctx, campaignID, &execstate.CampaignParams{MaxRetries: 3})
	_ = coord.CacheProfile(ctx, "p1", &db.Profile{Name: "crash", PID: 0x7f, DCS: 0xf6, BufferSize: 140, MaxConcatSMS: 1})

	// The writer only flushes when a change waits for its commit: the
	// periodic flush never comes before the crash.
	states := make(chan pipeline.CardStateChange, 1000)
	wctx, stop := context.WithCancel(ctx)
	go RunCardStateWriter(wctx, states, database, CardStateWriterConfig{MaxBatch: 10000, FlushInterval: time.Hour, Engine: owner.ID()}, zap.NewNop())
	t.Cleanup(stop)

	events := &pushed{}
	w := executor.NewCardWorker(database, coord, owner, time.Minute, crashKeys{}, nil, sms, log, events,
		pipeline.NewThrottle(), pipeline.NewChannelCardStateWriter(pipeline.CardStateShards{states}), NewCounterStore(NewDBCounterAllocator(database)), nil, zap.NewNop())
	return &engine{w: w, owner: owner, events: events, stop: stop}
}

func (e *engine) handle(t *testing.T, ev pipeline.CardEvent) {
	t.Helper()
	if ev.EventID == "" {
		ev.EventID = uuid.NewString()
	}
	if err := e.w.HandleCardEvent(context.Background(), &ev); err != nil {
		t.Fatalf("%s: %v", ev.Type, err)
	}
}

func TestCrashAfterSendKeepsTheCounter(t *testing.T) {
	database := testdb.DB(t)
	campaignID, cardID, appID := uuid.NewString(), uuid.NewString(), uuid.NewString()
	if err := database.Exec(`INSERT INTO campaigns (id, name, status, started_at) VALUES (?, 'crash-test', 'running', now())`, campaignID).Error; err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		database.Exec(`DELETE FROM card_states WHERE campaign_id = ?`, campaignID)
		database.Exec(`DELETE FROM card_counters WHERE card_id = ?`, cardID)
		database.Exec(`DELETE FROM campaigns WHERE id = ?`, campaignID)
	})
	// The campaign start's row (InitializeCampaign): pending, no counter.
	if err := database.Exec(`INSERT INTO card_states (card_group, card_id, campaign_id, status, current_step, retry_count, transition_seq, updated_at)
		VALUES (card_group(?), ?, ?, 'pending', 1, 0, 0, now())`, cardID, cardID, campaignID).Error; err != nil {
		t.Fatal(err)
	}
	testdb.Totals(t, database, campaignID)

	// First engine: sends the command, then dies before a periodic flush.
	sms := &crashSMS{t: t, db: database}
	first := startEngine(t, database, sms, discard{}, campaignID, appID)
	first.handle(t, pipeline.CardEvent{Type: "card.activate", CampaignID: campaignID, CardID: cardID, Step: 1})
	if len(sms.sent) != 1 {
		t.Fatalf("%d SMS sent, want 1", len(sms.sent))
	}
	sent := sms.sent[0]
	if sent.statusDB != "awaiting_dlr" || sent.counterDB == 0 {
		t.Errorf("when the SMS left, the database held %s with counter %d, want awaiting_dlr with the step's counter",
			sent.statusDB, sent.counterDB)
	}

	// Second engine on the same database, empty memory. It does what a
	// restarted engine does with the card's stored state: it plans a
	// pending card again; the sweeper times out a waiting one.
	second := startEngine(t, database, sms, discard{}, campaignID, appID)
	var row db.CardExecutionState
	if err := database.Where("campaign_id = ? AND card_id = ?", campaignID, cardID).Order("transition_seq DESC").First(&row).Error; err != nil {
		t.Fatal(err)
	}
	switch row.Status {
	case "pending":
		second.handle(t, pipeline.CardEvent{Type: "card.activate", CampaignID: campaignID, CardID: cardID, Step: row.CurrentStep, RetryCount: row.RetryCount})
	case "awaiting_dlr":
		second.handle(t, pipeline.CardEvent{Type: "card.response_timeout", CampaignID: campaignID, CardID: cardID, MsgID: row.LastMsgID.String(), Awaiting: row.Status})
		for _, ev := range second.events.take() {
			second.handle(t, ev)
		}
	default:
		t.Fatalf("stored state %s", row.Status)
	}

	if len(sms.sent) != 2 {
		t.Fatalf("%d SMS after the restart, want 2 (the command sent again)", len(sms.sent))
	}
	if again := sms.sent[1]; !bytes.Equal(again.packet, sent.packet) {
		t.Fatalf("after the restart the card got a different packet (new counter):\n first  %x\n second %x", sent.packet, again.packet)
	}
}
