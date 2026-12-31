package pgstore

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"ota-platform/internal/cardgroup"
	"ota-platform/internal/msgid"
	"ota-platform/internal/pipeline"
)

// storedAnswers are the receipts and answers that the message log has for
// messages whose card does not show them yet: the engine that stored them died
// before it stored the card's next state. The executor applies them.
type storedAnswers struct {
	n     atomic.Int64 // cards, to look without the lock
	mu    sync.Mutex
	cards map[string][]pipeline.CardEvent
}

func (s *storedAnswers) add(evs []pipeline.CardEvent) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cards == nil {
		s.cards = map[string][]pipeline.CardEvent{}
	}
	for _, ev := range evs {
		s.cards[ev.CardID] = append(s.cards[ev.CardID], ev)
	}
	s.n.Store(int64(len(s.cards)))
}

func (s *storedAnswers) forget(gone *[cardgroup.Count]bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for card := range s.cards {
		if n, ok := groupOf(card); ok && gone[n] {
			delete(s.cards, card)
		}
	}
	s.n.Store(int64(len(s.cards)))
}

// TakeStored returns the card's stored receipts and answers in their order, once.
func (o *Owner) TakeStored(cardID string) []pipeline.CardEvent {
	s := &o.stored
	if s.n.Load() == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	evs := s.cards[cardID]
	delete(s.cards, cardID)
	s.n.Store(int64(len(s.cards)))
	return evs
}

// KeepStored puts them back.
func (o *Owner) KeepStored(answers []pipeline.CardEvent) { o.stored.add(answers) }

// CardsWithStored lists the cards that TakeStored has something for.
func (o *Owner) CardsWithStored() []string {
	s := &o.stored
	if s.n.Load() == 0 {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.cards))
	for card := range s.cards {
		out = append(out, card)
	}
	return out
}

// storedPerQuery is how many messages one query looks up.
const storedPerQuery = 5000

// readStored looks up what the message log has for the messages that these
// cards still wait for, or that they can still answer. Add it to o.stored
// together with the cards: without its card an answer would be dropped.
func (o *Owner) readStored(ctx context.Context, c *ownedCampaign, rows []loadedCard) ([]pipeline.CardEvent, error) {
	type message struct {
		card *loadedCard
		id   uuid.UUID
	}
	var wanted []message
	for i := range rows {
		r := &rows[i]
		// Nothing was sent in this step, or the card is in its session: then the
		// answer to the trigger is only a record.
		if r.state.Counter == 0 || r.state.Status == "in_session" {
			continue
		}
		ids := r.state.MayHaveRun
		if !slices.Contains(ids, r.state.LastMsgID) {
			ids = append(slices.Clone(ids), r.state.LastMsgID)
		}
		for _, id := range ids {
			if u, err := uuid.Parse(id); err == nil {
				wanted = append(wanted, message{r, u})
			}
		}
	}
	var found []pipeline.CardEvent
	for part := range slices.Chunk(wanted, storedPerQuery) {
		ids := make([]string, len(part))
		cards := make(map[uuid.UUID]*loadedCard, len(part))
		from, to := msgid.Time(part[0].id), msgid.Time(part[0].id)
		for i, m := range part {
			ids[i], cards[m.id] = m.id.String(), m.card
			if at := msgid.Time(m.id); at.Before(from) {
				from = at
			} else if at.After(to) {
				to = at
			}
		}
		evs, err := o.storedOf(ctx, c, ids, from, to, cards)
		if err != nil {
			return nil, fmt.Errorf("read the stored answers of campaign %s: %w", c.key, err)
		}
		found = append(found, evs...)
	}
	if len(found) > 0 {
		o.logger.Info("answers stored and not applied yet", zap.String("campaign_id", c.key), zap.Int("events", len(found)))
	}
	return found, nil
}

func (o *Owner) storedOf(ctx context.Context, c *ownedCampaign, ids []string, from, to time.Time, cards map[uuid.UUID]*loadedCard) ([]pipeline.CardEvent, error) {
	list, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	// The answer to a message says more than its receipts: it comes first, and
	// they are left out then. The last row is the message itself, for the
	// key set in its KIc or KID (TS 102 225 5.1.2, octets 6 and 7 of the packet).
	res, err := o.db.WithContext(ctx).Raw(`
		SELECT message_id, event, COALESCE(dlr_status, ''), COALESCE(error_code, ''), deliver_report, COALESCE(serving_node, ''), por,
		       COALESCE(substring(secured_payload FROM 6 FOR 2), '')
		FROM message_events
		WHERE message_id IN (SELECT value::uuid FROM jsonb_array_elements_text(?::jsonb)) AND sent_at BETWEEN ? AND ? AND event IN (?, ?, ?)
		ORDER BY message_id, event DESC, event_at`,
		string(list), from, to, pipeline.EventMade, pipeline.EventReceipt, pipeline.EventAnswer).Rows()
	if err != nil {
		return nil, err
	}
	defer func() { _ = res.Close() }()
	var out []pipeline.CardEvent
	var answered uuid.UUID
	answers := map[string]int{} // message -> index in out
	for res.Next() {
		var id uuid.UUID
		var event int16
		var por, report, keys []byte
		ev := pipeline.CardEvent{CampaignID: c.key, Stored: true, Timestamp: time.Now()}
		if err := res.Scan(&id, &event, &ev.DLRStatus, &ev.ErrorCode, &report, &ev.ServingNode, &por, &keys); err != nil {
			return nil, err
		}
		if event == pipeline.EventMade {
			if i, ok := answers[id.String()]; ok && len(keys) == 2 {
				out[i].KVN = max(keys[0], keys[1]) >> 4
			}
			continue
		}
		if id == answered {
			continue
		}
		card := cards[id]
		ev.EventID, ev.CardID, ev.MsgID = uuid.NewString(), card.id.String(), id.String()
		if event == pipeline.EventAnswer {
			answered = id
			ev.Type = "card.stored_answer"
			if por != nil {
				if err := json.Unmarshal(por, &ev.PoR); err != nil {
					return nil, fmt.Errorf("PoR of message %s: %w", id, err)
				}
			}
			if card.state.Status == "awaiting_session" && ev.PoR != nil && ev.PoR.OK {
				continue // that is why it waits for its session
			}
			answers[ev.MsgID] = len(out)
			out = append(out, ev)
			continue
		}
		ev.Type = "card.dlr_received"
		// The SMS did not leave, or the SMSC refused it. Whether only for now is
		// not stored: the card tries again without losing an attempt.
		ev.Backpressure = ev.DLRStatus == pipeline.DLRFailedSubmit || ev.DLRStatus == pipeline.DLRFailedPartialSubmit
		if len(report) > 0 {
			ev.DeliverReportHex = hex.EncodeToString(report)
			if ud, err := pipeline.PoRInReport(report, ev.DLRStatus); err == nil && ud != nil {
				ev.HasPoR, ev.Transport, ev.PayloadHex = true, "deliver_report", hex.EncodeToString(ud)
			}
		}
		// A receipt that the card's state already shows changes nothing.
		waits := card.state.Status == "awaiting_dlr" && card.state.LastMsgID == ev.MsgID
		if waits || ev.HasPoR || slices.Contains(card.state.MayHaveRun, ev.MsgID) && pipeline.NotDelivered(ev.DLRStatus) {
			out = append(out, ev)
		}
	}
	return out, res.Err()
}
