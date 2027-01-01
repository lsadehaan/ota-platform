package executor

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/uuid"

	"ota-platform/internal/pipeline"
)

type places struct {
	mu    sync.Mutex
	at    pipeline.SMSPlace
	asked int
}

func (p *places) set(at pipeline.SMSPlace) { p.mu.Lock(); defer p.mu.Unlock(); p.at = at }

func (p *places) Where(context.Context, string) pipeline.SMSPlace {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.asked++
	return p.at
}

// sentNow is the id of a message of now, also by the clock of a synctest bubble:
// uuid.NewV7 does not go back in time.
func sentNow() string {
	id := uuid.Must(uuid.NewV7())
	for i, ms := 5, time.Now().UnixMilli(); i >= 0; i-- {
		id[i], ms = byte(ms), ms>>8
	}
	return id.String()
}

// sweep runs receiptChecks for d as the sweeper does, for a card that is overdue
// all the time, and returns after how long its time was up (0: it was not).
func sweep(r *receiptChecks, o []OverdueCard, d time.Duration, up *time.Time) time.Duration {
	start := time.Now()
	*up = time.Time{}
	for time.Since(start) < d && up.IsZero() {
		r.look(context.Background(), o, time.Now())
		synctest.Wait()
		time.Sleep(time.Second)
	}
	if up.IsZero() {
		return 0
	}
	return up.Sub(start)
}

// The time limit for a receipt starts when the SMS is on its way.
func TestReceiptTimeLimit(t *testing.T) {
	const limit = 2 * time.Minute
	for _, c := range []struct {
		name  string
		place pipeline.SMSPlace
		up    time.Duration // 0: not within 6 hours
		phone int
	}{
		{"in the engine", pipeline.PlaceEngine, 0, 0},
		{"in the SMSC", pipeline.PlaceSMSCQueue, 0, 0},
		{"waits for the phone", pipeline.PlaceSMSCRetry, 0, 1},
		{"on its way", pipeline.PlaceNetwork, limit, 0},
		{"ended", pipeline.PlaceEnded, limit, 0},
		{"SMSC does not know it", pipeline.PlaceUnknown, time.Nanosecond, 0},
		{"SMSC does not answer", pipeline.PlaceNotAnswered, 0, 0},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var up time.Time
				p := &places{at: c.place}
				r := newReceiptChecks(p, limit, func(OverdueCard) { up = time.Now() })
				o := []OverdueCard{{CampaignID: "c", CardID: "1", MsgID: sentNow(), Status: "awaiting_dlr"}}
				got := sweep(r, o, 6*time.Hour, &up)
				if c.up == 0 && !up.IsZero() || c.up > time.Second && (got < c.up || got > c.up+5*time.Second) || c.up == time.Nanosecond && up.IsZero() {
					t.Errorf("time up after %v, want %v", got, c.up)
				}
				if n := r.waitingForPhone()["c"]; n != c.phone {
					t.Errorf("%d wait for the phone, want %d", n, c.phone)
				}
				if c.place == pipeline.PlaceSMSCRetry && p.asked > 40 {
					t.Errorf("asked %d times in 6 hours", p.asked)
				}
				r.look(context.Background(), nil, time.Now())
				if len(r.cards) != 0 {
					t.Error("a card with its receipt is kept")
				}
			})
		})
	}
}

// A phone that comes back: the whole time limit from then.
func TestReceiptTimeLimitAfterThePhoneIsBack(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var up time.Time
		p := &places{at: pipeline.PlaceSMSCRetry}
		r := newReceiptChecks(p, 2*time.Minute, func(OverdueCard) { up = time.Now() })
		o := []OverdueCard{{CampaignID: "c", CardID: "1", MsgID: sentNow(), Status: "awaiting_dlr"}}
		sweep(r, o, 10*time.Hour, &up)
		p.set(pipeline.PlaceNetwork)
		if got := sweep(r, o, time.Hour, &up); got < 2*time.Minute || got > 2*time.Minute+longestWait {
			t.Errorf("time up after %v", got)
		}
		// For ever does not go: after its life a message has no receipt any more.
		p.set(pipeline.PlaceSMSCRetry)
		if sweep(r, o, 8*24*time.Hour, &up) == 0 {
			t.Error("waits for ever")
		}
	})
}
