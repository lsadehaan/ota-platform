package planner

import (
	"context"
	"sync"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	"go.uber.org/zap"

	"ota-platform/internal/pipeline"
)

// batchSize is how many cards of a campaign are prepared (keys and counters
// read) and handed on at a time.
const batchSize = 1000

// Work is the engine's memory of the cards to send (pgstore.Owner).
type Work interface {
	// Runnable lists the running campaigns that have cards to hand on.
	Runnable() []pipeline.RunnableCampaign
	// TakeCards returns activations for the campaign's next n cards: none if
	// it has no more or does not run.
	TakeCards(campaignID string, n int) []pipeline.CardEvent
	// Mine is false once another engine has the card.
	Mine(cardID string) bool
	// EnterAll starts work on the cards that this engine has and returns them.
	// It keeps them until leave is called.
	EnterAll(cards []pipeline.CardEvent) (mine []pipeline.CardEvent, leave func())
}

// Preloader reads the keys and counters of many cards at once into the
// executor's caches. If nil, the executor looks the cards up one by one.
type Preloader interface {
	PreloadCards(ctx context.Context, campaignID string, cardIDs []string) error
}

// Publisher hands a card event to the executor. It blocks while the
// executor's activate channel is full: that is the planner's backpressure.
type Publisher interface {
	Publish(ctx context.Context, message interface{}) error
}

// Service feeds the cards of running campaigns to the executor. Each running
// campaign with cards to send gets one dispatcher, which takes them in batches
// and publishes them, paced by the campaign's throttle. So a big or slow
// campaign does not hold up the others.
type Service struct {
	work         Work
	publisher    Publisher
	preloader    Preloader
	throttle     *pipeline.Throttle
	link         *pipeline.LinkGate    // nil: always open
	windows      *pipeline.SendWindows // nil: campaigns send at any time
	sessions     Sessions              // nil: no SCP81
	logger       *zap.Logger
	pollInterval time.Duration

	mu     sync.Mutex
	active map[string]bool // campaigns with a running dispatcher
	wg     sync.WaitGroup

	cardsPublished  metric.Int64Counter
	preloadFailures metric.Int64Counter
}

func NewService(work Work, publisher Publisher, preloader Preloader, throttle *pipeline.Throttle, pollInterval time.Duration, logger *zap.Logger) *Service {
	meter := otel.Meter("campaign-planner")
	cardsPublished, err := meter.Int64Counter("ota.planner.cards_published", metric.WithDescription("Cards handed to the executor"))
	if err != nil {
		logger.Warn("create planner cards_published metric", zap.Error(err))
	}
	preloadFailures, err := meter.Int64Counter("ota.planner.preload_failures",
		metric.WithDescription("Batches whose card keys or counters could not be loaded in one go (their cards are looked up one by one)"))
	if err != nil {
		logger.Warn("create planner preload_failures metric", zap.Error(err))
	}
	return &Service{
		work:            work,
		publisher:       publisher,
		preloader:       preloader,
		throttle:        throttle,
		logger:          logger,
		pollInterval:    pollInterval,
		active:          make(map[string]bool),
		cardsPublished:  cardsPublished,
		preloadFailures: preloadFailures,
	}
}

// SetLinkGate makes the planner hold new cards while sending on the SMSC
// link is off, or while there is no link.
func (s *Service) SetLinkGate(g *pipeline.LinkGate) { s.link = g }

// SetSendWindows makes the planner hold a campaign's cards outside its send
// window. The planner names a campaign's window when it starts dispatching it.
func (s *Service) SetSendWindows(w *pipeline.SendWindows) { s.windows = w }

// Sessions is the SCP81 server, which has room for a number of cards at a time.
type Sessions interface {
	// WaitLine blocks while cards of the campaign wait for room.
	WaitLine(ctx context.Context, campaignID string) error
}

// SetSessions makes the planner hold a campaign's cards while others of it
// wait for an SCP81 session.
func (s *Service) SetSessions(x Sessions) { s.sessions = x }

// Run starts dispatchers for running campaigns with cards to send until ctx
// ends, then waits for them to stop.
func (s *Service) Run(ctx context.Context) {
	ticker := time.NewTicker(s.pollInterval)
	defer ticker.Stop()
	for {
		s.startDispatchers(ctx)
		select {
		case <-ctx.Done():
			s.wg.Wait()
			return
		case <-ticker.C:
		}
	}
}

func (s *Service) startDispatchers(ctx context.Context) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, c := range s.work.Runnable() {
		if s.active[c.ID] {
			continue
		}
		win, err := pipeline.ParseSendWindow(c.SendWindow)
		if err != nil {
			s.logger.Warn("campaign send window unreadable, sending at any time", zap.String("campaign_id", c.ID), zap.Error(err))
		}
		s.windows.Set(c.ID, win)
		s.active[c.ID] = true
		s.wg.Add(1)
		go s.dispatch(ctx, c.ID, c.Throttle)
	}
}

// dispatch publishes the campaign's cards until none is left, the campaign
// stops running, or ctx ends.
func (s *Service) dispatch(ctx context.Context, campaignID string, perSec int) {
	defer s.wg.Done()
	defer func() {
		s.mu.Lock()
		delete(s.active, campaignID)
		s.mu.Unlock()
	}()
	for ctx.Err() == nil {
		cards := s.work.TakeCards(campaignID, batchSize)
		if len(cards) == 0 || !s.publish(ctx, campaignID, cards, perSec) {
			return
		}
	}
}

// publish hands the cards to the executor, perSec at most per second when the
// campaign is throttled. It returns false when ctx ended.
func (s *Service) publish(ctx context.Context, campaignID string, cards []pipeline.CardEvent, perSec int) bool {
	// A batch whose preload fails is still published: one unreadable key
	// fails the whole batch, and looked up one by one only that card fails,
	// with its reason. It is slower, so it is an error in the log and in
	// ota.planner.preload_failures.
	if s.preloader != nil {
		// Keys and counters may only be cached while the cards are here: an
		// engine that has them in between can change both.
		mine, leave := s.work.EnterAll(cards)
		cards = mine
		ids := make([]string, len(cards))
		for i, ev := range cards {
			ids[i] = ev.CardID
		}
		err := s.preloader.PreloadCards(ctx, campaignID, ids)
		leave()
		if err != nil {
			if ctx.Err() != nil {
				return false
			}
			s.logger.Error("preload failed, the cards are looked up one by one",
				zap.String("campaign_id", campaignID), zap.Int("cards", len(ids)), zap.Error(err))
			if s.preloadFailures != nil {
				s.preloadFailures.Add(ctx, 1)
			}
		}
	}
	for _, event := range cards {
		if !s.work.Mine(event.CardID) {
			continue // it must not use up the throttle
		}
		err := s.link.Wait(ctx)
		if err == nil {
			err = s.windows.Wait(ctx, campaignID)
		}
		if err == nil && s.sessions != nil {
			err = s.sessions.WaitLine(ctx, campaignID)
		}
		if err == nil {
			err = s.throttle.Wait(ctx, campaignID, event.Step, perSec)
		}
		if err == nil {
			err = s.publisher.Publish(ctx, event)
		}
		if err != nil {
			return false // only the shutdown stops a publish
		}
	}
	if s.cardsPublished != nil {
		s.cardsPublished.Add(ctx, int64(len(cards)))
	}
	return true
}
