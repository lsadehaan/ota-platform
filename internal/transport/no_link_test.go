package transport_test

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/idnteq/go-smsc/smpp"
	"ota-platform/internal/executor"
	"ota-platform/internal/pipeline"
	"ota-platform/internal/transport"
)

// While there is no link to the SMSC the cards wait, however long it takes, and
// keep their attempts: here each has only one, and the SMSC is away for several
// times the submit timeout.
func TestCardsWaitForTheLink(t *testing.T) {
	for _, tc := range []struct {
		name    string
		startUp bool // the SMSC is there when the engine starts, and leaves before the campaign
	}{{"away from the start", false}, {"lost", true}} {
		t.Run(tc.name, func(t *testing.T) {
			smsc := startSlowSMSC(t, time.Millisecond)
			if !tc.startUp {
				smsc.stop()
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			bus := pipeline.NewBus(pipeline.BusConfig{Events: 100, MessageLog: 1000, MessageWriters: 1, CardStates: 1000})
			go bus.FollowUps.Run(ctx)
			coord := newMemCoord()
			worker := executor.NewCardWorker(nil, coord, nil, time.Hour, memKeys{}, nil,
				pipeline.NewSMSProducer(bus.SendSMSCh, bus.Outbox), discard{}, bus.FollowUps, pipeline.NewThrottle(),
				memStates{}, &memCounters{n: map[string]int64{}}, nil, zap.NewNop())
			gw := transport.NewInProcessGateway(
				smpp.Config{Host: "127.0.0.1", Port: smsc.port, SystemID: "test", Password: "test", EnquireLinkSec: 30},
				smpp.PoolConfig{Connections: 1, WindowSize: 4, DeliverWorkers: 1, DeliverQueueSize: 100,
					SubmitTimeout: 300 * time.Millisecond, ReconnectDelay: 100 * time.Millisecond},
				bus, noMT{}, alone{}, noMSISDN{}, zap.NewNop())
			if err := gw.Start(ctx); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = gw.Close() }()
			pool := func(first *pipeline.EventQueue, ch <-chan pipeline.CardEvent) {
				for range 4 {
					go func() {
						for {
							ev, ok := first.Take(ctx, ch)
							if !ok {
								return
							}
							_ = worker.HandleCardEvent(context.WithoutCancel(ctx), &ev)
						}
					}()
				}
			}
			pool(bus.FollowUps, bus.ActivateCh)
			pool(nil, bus.DLRCh)
			for range 4 {
				go func() {
					for {
						select {
						case msg := <-bus.SendSMSCh:
							_ = gw.HandleSendSMS(context.WithoutCancel(ctx), msg)
						case <-ctx.Done():
							return
						}
					}
				}()
			}
			if tc.startUp {
				smsc.stop()
				for gw.ActiveConnections() > 0 {
					time.Sleep(5 * time.Millisecond)
				}
			}

			const cards = 20
			for range cards {
				bus.ActivateCh <- pipeline.CardEvent{Type: "card.activate", EventID: uuid.NewString(), CampaignID: "camp", CardID: uuid.NewString(), Step: 1}
			}
			time.Sleep(3 * time.Second)
			if failed := coord.count("failed") + coord.count("unknown"); failed > 0 {
				t.Fatalf("%d of %d cards used up their attempt without a link", failed, cards)
			}
			smsc.start()
			for deadline := time.Now().Add(15 * time.Second); coord.count("awaiting_por") < cards; time.Sleep(20 * time.Millisecond) {
				if time.Now().After(deadline) {
					t.Fatalf("15 s after the SMSC is back %d of %d cards have their receipt, %d failed, %d unknown",
						coord.count("awaiting_por"), cards, coord.count("failed"), coord.count("unknown"))
				}
			}
			if n := smsc.submits.Load(); n != cards {
				t.Fatalf("%d SMS for %d cards", n, cards)
			}
		})
	}
}
