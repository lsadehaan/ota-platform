package testdb

import (
	"context"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// Recorder is a GORM logger that keeps the statements, with their values
// filled in.
type Recorder struct {
	logger.Interface
	mu  sync.Mutex
	sql []string
}

// NewRecorder creates a Recorder; set it as the Logger of a gorm.Session.
func NewRecorder() *Recorder { return &Recorder{Interface: logger.Discard} }

func (r *Recorder) LogMode(logger.LogLevel) logger.Interface { return r }

func (r *Recorder) Trace(_ context.Context, _ time.Time, fc func() (string, int64), _ error) {
	s, _ := fc()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sql = append(r.sql, s)
}

// Take returns the statements since the last call.
func (r *Recorder) Take() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := r.sql
	r.sql = nil
	return out
}

var chunkScan = regexp.MustCompile(`on (_hyper_\d+_\d+_chunk)\b`)

// Bounded runs a SELECT, INSERT, UPDATE or DELETE again and fails the test if
// it reads more than days chunks of the hypertables, which have one for a day.
func Bounded(t *testing.T, database *gorm.DB, days int, sql string, args ...any) {
	t.Helper()
	switch verb, _, _ := strings.Cut(strings.ToUpper(strings.TrimSpace(sql)), " "); strings.TrimSpace(verb) {
	case "SAVEPOINT", "ROLLBACK", "RELEASE", "SET", "FETCH": // FETCH: its DECLARE is checked
		return
	}
	if len(args) == 0 {
		sql = strings.ReplaceAll(sql, "?", "??")
	}
	var lines []string
	if err := database.Raw("EXPLAIN (ANALYZE, COSTS OFF, TIMING OFF) "+sql, args...).Scan(&lines).Error; err != nil {
		t.Fatalf("%v\n%s", err, sql)
	}
	chunks := map[string]bool{}
	for _, l := range lines {
		if m := chunkScan.FindStringSubmatch(l); m != nil && !strings.Contains(l, "never executed") {
			chunks[m[1]] = true
		}
	}
	if len(chunks) > days {
		t.Errorf("reads %d chunks, at most %d expected:\n%s", len(chunks), days, sql)
	}
}

// History fills days days before today with a card state and a sent message
// of the card a day, of the campaign, which must exist.
func History(t *testing.T, database *gorm.DB, campaign, card string, days int) {
	t.Helper()
	for d := 1; d <= days; d++ {
		if err := database.Exec(`INSERT INTO card_states (campaign_id, card_group, card_id, transition_seq, updated_at, status)
			VALUES (?, card_group(?), ?, ?, now() - make_interval(days => ?), 'completed')`, campaign, card, card, d, d).Error; err != nil {
			t.Fatal(err)
		}
		if err := database.Exec(`INSERT INTO message_events (message_id, sent_at, event_at, event, card_id, campaign_id, direction, status, smpp_message_id, serving_node)
			SELECT id, message_time(id), now(), 0, ?, ?, 'MT', 'sent', 'bounded', '491710000000' FROM (SELECT (lpad(to_hex((extract(epoch FROM now())*1000)::bigint
			- ?::bigint * 86400000), 12, '0') || '7' || substr(md5(random()::text), 1, 3) || '8' || substr(md5(random()::text), 1, 15))::uuid AS id) i`,
			card, campaign, d).Error; err != nil {
			t.Fatal(err)
		}
	}
}
