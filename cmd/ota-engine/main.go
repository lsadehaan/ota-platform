// Package main provides the OTA Engine single-binary entry point that wires
// together the control plane API, campaign planner, card executor workers,
// and an in-process SMPP gateway connected via Go channels.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"github.com/idnteq/go-smsc/smpp"

	"ota-platform/internal/bootstrap"
	"ota-platform/internal/cluster"
	"ota-platform/internal/controlplane"
	"ota-platform/internal/db"
	"ota-platform/internal/derive"
	"ota-platform/internal/execstate"
	"ota-platform/internal/executor"
	"ota-platform/internal/geo"
	"ota-platform/internal/integration"
	"ota-platform/internal/keyrotation"
	"ota-platform/internal/keystore"
	"ota-platform/internal/observability"
	"ota-platform/internal/pgstore"
	"ota-platform/internal/pipeline"
	"ota-platform/internal/planner"
	"ota-platform/internal/scp81"
	"ota-platform/internal/stagemetrics"
	"ota-platform/internal/transport"
)

func main() {
	logger := bootstrap.NewLogger()
	ctx, cancel := bootstrap.SignalContext()
	defer cancel()

	if err := run(ctx, logger); err != nil {
		logger.Fatal("ota-engine failed", zap.Error(err))
	}
}

func run(ctx context.Context, logger *zap.Logger) error {
	cfg, err := loadConfig()
	if err != nil {
		return fmt.Errorf("configuration: %w", err)
	}

	// 1. OTel
	shutdownTelemetry, metricsHandler, err := observability.Init(ctx, "ota-engine", integration.InstanceFromEnv(), logger)
	if err != nil {
		return fmt.Errorf("init telemetry: %w", err)
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := shutdownTelemetry(shutdownCtx); err != nil {
			logger.Warn("telemetry shutdown failed", zap.Error(err))
		}
	}()

	// Shutdown runs in stages, each with its own context: the planner and
	// the gateway stop first, then the workers finish the event in hand,
	// then the writers drain their channels into Postgres.
	runCtx, stopRun := context.WithCancel(context.Background())
	defer stopRun()
	workersCtx, stopWorkers := context.WithCancel(context.Background())
	defer stopWorkers()
	writersCtx, stopWriters := context.WithCancel(context.Background())
	defer stopWriters()

	if err := pgstore.SetCounterFloor(os.Getenv("ENGINE_COUNTER_FLOOR")); err != nil {
		return err
	}

	// 2. Postgres (GORM): the only authoritative store.
	database := bootstrap.MustGormDB(logger)
	sqlDB, err := database.DB()
	if err != nil {
		return fmt.Errorf("database handle: %w", err)
	}
	// The card states have connections of their own, on which a commit is on
	// disk when it is reported, whatever the server's default is: a send that
	// is lost in a crash would be sent again with a new counter.
	stateDB, err := db.ConnectDurable(os.Getenv("DATABASE_URL"), cfg.bus.StateWriters)
	if err != nil {
		return err
	}

	// 3. Pipeline bus (Go channels).
	bus := pipeline.NewBus(cfg.bus)
	bus.RegisterMetrics()
	throttle := pipeline.NewThrottle()

	// The engine's cards: take its share of them and load the campaigns that
	// have not ended, before anything else works on the database or the SMSC
	// link. It counts as able to send once the link is up; until then other
	// engines keep the cards.
	var forget []func(gone func(cardID string) bool) // added below, before owner.Run
	var scpMgr *scp81.Manager
	owner := pgstore.NewOwner(database, integration.InstanceFromEnv(), logger.Named("owner"))
	peers := cluster.NewPeers(cfg.cluster, owner, logger.Named("cluster"))
	owner.SetReady(false)
	owner.Share(pgstore.Sharing{
		URL:         peers.URL(),
		Check:       peers.Check,
		Connections: sqlDB.Stats().MaxOpenConnections + cfg.bus.StateWriters,
		Drain:       bus.Drain,
		Busy: func() map[int16]bool {
			if scpMgr == nil {
				return nil
			}
			return scpMgr.Busy()
		},
		Forget: func(gone func(cardID string) bool) {
			for _, f := range forget {
				f(gone)
			}
		},
		Part: throttle.SetPart,
	})
	err = owner.Start(ctx, func(err error) {
		logger.Fatal("another engine took over, stopping", zap.Error(err))
	})
	if err != nil {
		return fmt.Errorf("take over the cards: %w", err)
	}

	// 4. Stores.
	queryStore := pgstore.NewQueryStore(database)
	counterReader := pgstore.NewCardCounterReader(database, logger.Named("counters"))
	ksCfg, err := keystore.ConfigFromEnv()
	if err != nil {
		logger.Fatal("key store configuration", zap.Error(err))
	}
	keyStore, err := keystore.Open(ksCfg, database)
	if err != nil {
		logger.Fatal("key store", zap.Error(err))
	}
	execKeys, cryptoProvider, err := keystore.Build(ksCfg, keyStore, database, logger.Named("keystore"))
	if err != nil {
		logger.Fatal("key store backend", zap.Error(err))
	}
	counterStore := pgstore.NewCounterStore(pgstore.NewDBCounterAllocator(database))
	coordination := pgstore.NewCoordinationStore(owner)
	gwCoordination := pgstore.NewGatewayCoordinationStore(database, owner)
	msisdnResolver := pgstore.NewMSISDNResolver(database)

	// 5. Channel producers.
	smsProducer := pipeline.NewSMSProducer(bus.SendSMSCh, bus.Outbox)
	logProducer := pipeline.NewLogProducer(bus.MessageLog, cfg.bus.MessageLogOff)
	windows := pipeline.NewSendWindows()
	stateWriter := pipeline.NewChannelCardStateWriter(bus.CardStates)
	logProducer.RegisterDropMetric()

	// 6. WebSocket hub.
	wsHub := controlplane.NewWSHub(logger.Named("ws"))
	go wsHub.Run(runCtx)

	// 7. Executor.
	cardWorker := executor.NewService(
		database,
		coordination,
		owner,
		cfg.responseTimeout,
		execKeys,
		cryptoProvider, // nil: software crypto with the unwrapped keys
		smsProducer, logProducer, bus.FollowUps, throttle, stateWriter,
		counterStore,
		&wsHubAdapter{hub: wsHub},
		logger.Named("executor"),
	)
	// Keys computed from master keys (docs/key-derivation.md).
	hsm, err := derive.ProviderFromEnv(logger.Named("hsm"))
	if err != nil {
		logger.Fatal("HSM for master keys", zap.Error(err))
	}
	if hsm != nil {
		defer func() { _ = hsm.Close() }()
	}
	derivation := derive.NewService(database, keyStore, hsm, logger.Named("derive"))
	// SCP81 (enabled by SCP81_SOCKET_DIR): the admin server behind the
	// scp81-tlsd terminator; triggers go out as the command of scp81 campaigns.
	scpCfg, err := scp81.ConfigFromEnv()
	if err != nil {
		logger.Fatal("SCP81 configuration", zap.Error(err))
	}
	if scpCfg != nil {
		psk, err := keystore.BuildPSK(ksCfg, keyStore, derivation, logger.Named("psk"))
		if err != nil {
			logger.Fatal("SCP81 PSK provider", zap.Error(err))
		}
		scpCfg.AnswerTimeout = cfg.responseTimeout
		scpMgr = scp81.NewManager(scpCfg, database, keyStore, psk, bus.FollowUps, logger.Named("scp81"))
		scpMgr.SetPeers(peers)
		forget = append(forget, scpMgr.ForgetCards)
		scpMgr.SetRunning(func(ctx context.Context, campaignID string) bool {
			status, err := owner.GetCampaignStatus(ctx, campaignID)
			return err != nil || status == "running"
		})
		scpMgr.SetWaited(func(ctx context.Context, cardID string) *scp81.Waited {
			campaignID, err := owner.ActiveCampaign(ctx, cardID)
			if err != nil || campaignID == "" {
				return nil
			}
			state, err := owner.GetCardState(ctx, campaignID, cardID)
			if err != nil || state == nil {
				return nil
			}
			switch state.Status {
			case "awaiting_dlr", "awaiting_por", "awaiting_session":
			default:
				return nil // another trigger is due, or the session began
			}
			return &scp81.Waited{CampaignID: campaignID, MsgID: state.LastMsgID, Attempt: state.RetryCount}
		}, owner.Enter, owner.Fence)
		if err := scpMgr.RegisterMetrics(otel.Meter("ota-engine")); err != nil {
			logger.Warn("SCP81 metrics", zap.Error(err))
		}
		cardWorker.SetSCP81(scpMgr)
		go func() {
			if err := scpMgr.Run(runCtx); err != nil {
				logger.Error("SCP81 admin server stopped", zap.Error(err))
			}
		}()
	}
	forget = append(forget, counterStore.EvictCards, cardWorker.ForgetCards)
	cardWorker.SetSendWindows(windows)
	cardWorker.SetKeyRotator(keyrotation.New(keyStore, database, owner.Fence))
	cardWorker.StartCacheSweeper(runCtx)

	// 8. Planner.
	preloader := pgstore.NewBatchPreloader(database, counterStore, keyStore, cardWorker, logger.Named("preloader"))
	plannerSvc := planner.NewService(owner, pipeline.NewPlannerPublisher(bus.ActivateCh), preloader, throttle, cfg.plannerPoll, logger.Named("planner"))
	plannerSvc.SetSendWindows(windows)
	if scpMgr != nil {
		plannerSvc.SetSessions(scpMgr)
	}

	// 9. In-process SMPP gateway.
	gateway := transport.NewInProcessGateway(cfg.smpp, cfg.pool, bus, gwCoordination, cardOwners{owner, peers}, msisdnResolver, logger.Named("gateway"))
	forget = append(forget, gateway.ForgetCards)

	deliver := func(to func(context.Context, *smpp.Deliver) error) func(context.Context, []byte) (any, error) {
		return func(ctx context.Context, in []byte) (any, error) {
			var d smpp.Deliver
			if err := json.Unmarshal(in, &d); err != nil {
				return nil, err
			}
			err := to(ctx, &d)
			if errors.Is(err, transport.ErrNotMine) {
				err = fmt.Errorf("%w: %w", cluster.ErrRefused, err)
			}
			return nil, err
		}
	}
	peers.Handle("deliver", deliver(gateway.Deliver))
	peers.Handle("deliver-own", deliver(gateway.DeliverOwn))
	peers.Handle("holds", func(_ context.Context, in []byte) (any, error) {
		var msgID string
		if err := json.Unmarshal(in, &msgID); err != nil {
			return nil, err
		}
		if !bus.Outbox.Has(msgID) {
			return nil, cluster.ErrRefused
		}
		return nil, nil
	})
	peers.Handle("wants", func(ctx context.Context, in []byte) (any, error) {
		var m transport.MessageRef
		if err := json.Unmarshal(in, &m); err != nil {
			return nil, err
		}
		if !owner.Mine(m.CardID) {
			return nil, cluster.ErrRefused // also while its state is still being read
		}
		return waitsFor(ctx, owner, m)
	})
	// SMS wait at the gate while sending is switched off or there is no link.
	linkGate := pipeline.NewLinkGate()
	linkGate.SetLink(false)
	sendGate := pipeline.NewSendGate(gateway.Load(), func() bool { return throttle.Cap() > 0 }, linkGate.SetFull, logger.Named("send-gate"))
	if err := sendGate.RegisterMetrics(otel.Meter("ota-engine")); err != nil {
		logger.Warn("send gate metrics", zap.Error(err))
	}
	gateway.SetPace(sendGate, throttle)
	throttle.SetOutbox(bus.Outbox)
	cardWorker.SetSMSLocator(gateway)
	go cardWorker.RunSweeper(runCtx, cfg.sweepInterval)
	go sendGate.Run(workersCtx) // the last SMS of a stop pass it too
	go watchReady(runCtx, gateway.ActiveConnections, owner.SetReady, linkGate.SetLink, logger)

	// The engine as a stage of the SMS chain: how full it is (pipeline_stage_*).
	var rateLimit atomic.Int64
	go watchRunningCampaigns(runCtx, database, throttle, windows, scpMgr, &rateLimit, logger.Named("throttle"))
	cardWorker.SetLinkGate(linkGate)
	plannerSvc.SetLinkGate(linkGate)
	go controlplane.WatchSMSCLink(runCtx, database, linkGate, throttle, logger.Named("smsc-link"))
	queueDepth := func() int64 { return int64(len(bus.SendSMSCh)) + sendGate.Waiting() + throttle.Queued() }
	if err := stagemetrics.RegisterFill(otel.Meter("ota-engine-stage"), stagemetrics.Fill{
		Inflight:   gateway.WindowInUse,
		Capacity:   gateway.WindowCapacity,
		RateLimit:  rateLimit.Load,
		QueueDepth: queueDepth,
	}); err != nil {
		logger.Warn("stage metrics", zap.Error(err))
	}

	// 10. Campaign service + API.
	campaignSvc := controlplane.NewCampaignService(database, coordination, queryStore, wsHub, logger.Named("campaign"))
	api, err := controlplane.NewAPI(database, campaignSvc, queryStore, keyStore, counterReader, wsHub, logger.Named("api"))
	if err != nil {
		return err
	}
	api.SetChannelStats(bus)
	api.SetWork(owner)
	api.SetThrottle(throttle)
	api.SetSendWindows(windows)
	api.SetCounterEvicter(counterStore)
	api.SetMetrics(metricsHandler)
	api.SetSMSCLink(smscLink{gateway, sendGate}, linkGate, queueDepth)
	api.SetWaitingForPhone(cardWorker.WaitingForPhone)
	api.SetDerivation(derivation)
	if scpMgr != nil {
		api.SetSCP81(scpMgr)
	}
	api.SetPeers(peers)
	go wsHub.RunSharing(runCtx)
	// Campaign globe: the projector of real campaigns and the simulator.
	globe := geo.NewService(sqlDB, logger.Named("globe"))
	api.SetGeo(globe)
	go globe.Run(runCtx)

	// 11. Workers.
	var workers sync.WaitGroup
	// The activations stop first, while the SMS they stored can still go out.
	var activating sync.WaitGroup
	activateCtx, stopActivating := context.WithCancel(context.Background())
	defer stopActivating()
	go bus.FollowUps.Run(activateCtx)
	startWorkerPool(activateCtx, &activating, bus.FollowUps, bus.ActivateCh, cardWorker.HandleCardEvent, cfg.activateWorkers, logger.Named("activate-pool"))
	startWorkerPool(workersCtx, &workers, nil, bus.DLRCh, cardWorker.HandleCardEvent, cfg.dlrWorkers, logger.Named("dlr-pool"))
	startWorkerPool(workersCtx, &workers, nil, bus.MOCh, cardWorker.HandleCardEvent, cfg.moWorkers, logger.Named("mo-pool"))
	// A sender per place in the SMPP window: fewer would keep it from filling.
	sendersCtx, stopSenders := context.WithCancel(context.Background())
	defer stopSenders()
	var senders sync.WaitGroup
	for range cfg.pool.Connections * cfg.pool.WindowSize {
		senders.Add(1)
		go func() {
			defer senders.Done()
			send := func(msg pipeline.SendSMSMessage) {
				if err := gateway.HandleSendSMS(context.WithoutCancel(sendersCtx), msg); err != nil {
					logger.Warn("gateway send error", zap.Error(err))
				}
			}
			for {
				select {
				case msg := <-bus.SendSMSCh:
					send(msg)
					continue
				case <-sendersCtx.Done():
				}
				for { // the rest: nothing puts in more now
					select {
					case msg := <-bus.SendSMSCh:
						send(msg)
					default:
						return
					}
				}
			}
		}()
	}

	// 12. Batched writers.
	var writers sync.WaitGroup
	stateWriterCfg := cfg.stateWriter
	stateWriterCfg.Engine = owner.ID()
	stateWriterCfg.OnFatal = func(err error) {
		// Fail-stop: the engine's memory has moved past what the database
		// holds. A restart resumes from the database, where every send
		// is stored before it left.
		logger.Fatal("card states cannot be stored, stopping", zap.Error(err))
	}
	for _, ch := range bus.CardStates {
		writers.Add(1)
		go func() {
			defer writers.Done()
			pgstore.RunCardStateWriter(writersCtx, ch, stateDB, stateWriterCfg, logger.Named("card-state-writer"))
		}()
	}
	// One writer per message log channel (ENGINE_MSG_WRITER_WORKERS).
	for _, ch := range bus.MessageLog {
		writers.Add(1)
		go func() {
			defer writers.Done()
			pgstore.RunMessageWriter(writersCtx, ch, database, cfg.msgWriter, logger.Named("message-writer"))
		}()
	}

	// Everything the other engines call is there now.
	clusterSrv := &http.Server{Handler: peers.Handler(), ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 2 * time.Minute}
	errCh := make(chan error, len(cfg.apiAddrs)+1)
	if cfg.cluster != nil {
		if err := serve(clusterSrv, cfg.cluster.Addr, errCh); err != nil {
			return err
		}
		logger.Info("other engines reach this one", zap.String("addr", cfg.cluster.Addr), zap.String("url", cfg.cluster.URL))
	}
	go owner.Run(runCtx)

	// 13. Campaign completion and scheduled starts.
	go controlplane.RunCompletionChecker(runCtx, peers.First, queryStore, wsHub, logger.Named("completion-checker"))
	go campaignSvc.RunScheduler(runCtx)
	go controlplane.RunRetention(runCtx, database, logger.Named("retention"))

	// 14. Planner.
	plannerDone := make(chan struct{})
	go func() {
		plannerSvc.Run(runCtx)
		close(plannerDone)
	}()

	// 15. SMPP.
	if err := gateway.Start(runCtx); err != nil {
		return fmt.Errorf("gateway start: %w", err)
	}

	// 16. HTTP: one listener per address.
	srv := &http.Server{
		Handler:      api.SetupRouter(),
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 5 * time.Minute,
		IdleTimeout:  120 * time.Second,
	}
	for _, addr := range cfg.apiAddrs {
		if err := serve(srv, addr, errCh); err != nil {
			return err
		}
		logger.Info("OTA Engine listening", zap.String("addr", addr))
	}

	var runErr error
	select {
	case <-ctx.Done():
	case runErr = <-errCh:
	}

	// Shutdown, in order.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		logger.Error("HTTP server shutdown error", zap.Error(err))
	}
	stopRun() // planner, sweepers, scheduler, completion checker
	<-plannerDone
	// What the workers have in hand goes out. An SMS that the SMSC does not take
	// within a few seconds fails, which the receipt workers store.
	closeGateway := sync.OnceFunc(func() { _ = gateway.Close() })
	stopPatience := time.AfterFunc(sendPatience, closeGateway)
	stopActivating()
	activating.Wait()
	stopSenders()
	senders.Wait()
	stopPatience.Stop()
	closeGateway() // no more receipts
	if err := clusterSrv.Shutdown(shutdownCtx); err != nil {
		logger.Error("cluster server shutdown error", zap.Error(err))
	}
	stopWorkers() // each worker finishes the event in hand
	workers.Wait()
	stopWriters() // drain the channels into Postgres
	writers.Wait()
	releaseCtx, cancelRelease := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancelRelease()
	if err := owner.GiveUp(releaseCtx); err != nil {
		logger.Warn("give up the claim on the cards, the next engine waits until it ends", zap.Error(err))
	}
	logger.Info("OTA Engine shutdown complete")
	return runErr
}

// serve answers requests on addr. An error after the start goes to errs.
func serve(srv *http.Server, addr string, errs chan<- error) error {
	ln, err := listen(addr)
	if err != nil {
		return fmt.Errorf("listen %s: %w", addr, err)
	}
	go func() {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errs <- err
		}
	}()
	return nil
}

// sendPatience is how long a stopping engine tries to send what is stored as
// sent.
const sendPatience = 5 * time.Second

// linkPatience is how long the SMSC link may be down before the engine leaves
// its cards to engines that can send.
const linkPatience = 30 * time.Second

// watchReady tells the gate whether there is a link to the SMSC, and the other
// engines whether this one can send.
func watchReady(ctx context.Context, connections func() int, setReady, setLink func(bool), logger *zap.Logger) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	ready, lastUp := false, time.Now()
	for {
		up := connections() > 0
		setLink(up)
		switch {
		case up:
			lastUp = time.Now()
			if !ready {
				ready = true
				setReady(true)
			}
		case ready && time.Since(lastUp) > linkPatience:
			ready = false
			setReady(false)
			logger.Warn("no link to the SMSC: other engines that have one take over the cards")
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// cardOwners is where the gateway's messages belong.
type cardOwners struct {
	*pgstore.Owner
	peers *cluster.Peers
}

func (c cardOwners) PassOn(ctx context.Context, cardID string, d *smpp.Deliver) error {
	return c.peers.PassOn(ctx, cardID, "deliver", d)
}

func (c cardOwners) Wanted(ctx context.Context, m transport.MessageRef) bool {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	e := c.Elsewhere(m.CardID)
	if e == nil {
		wanted, err := waitsFor(ctx, c.Owner, m)
		return err != nil || wanted
	}
	wanted := false
	return c.peers.Call(ctx, e.URL, "wants", m, &wanted) != nil || wanted
}

// waitsFor: the card waits for the answer to the message. Also true while the
// card's state is not known.
func waitsFor(ctx context.Context, owner *pgstore.Owner, m transport.MessageRef) (bool, error) {
	state, err := owner.GetCardState(ctx, m.CampaignID, m.CardID)
	if err != nil {
		return false, err
	}
	return state == nil || state.LastMsgID == m.MsgID && execstate.WaitsForAnswer(state.Status), nil
}

func (c cardOwners) Holds(ctx context.Context, msgID string) (bool, error) {
	return c.peers.Find(ctx, "holds", msgID)
}

func (c cardOwners) Offer(ctx context.Context, d *smpp.Deliver) bool {
	return c.peers.Offer(ctx, "deliver-own", d)
}

// listen opens a TCP listener; on Linux with IP_FREEBIND, so that an address
// of an overlay interface (e.g. Nebula) can be bound before it is up.
func listen(addr string) (net.Listener, error) {
	lc := net.ListenConfig{Control: freebind}
	return lc.Listen(context.Background(), "tcp", addr)
}

// startWorkerPool launches n goroutines that hand CardEvents to the card
// worker, from first (nil: none) before ch. They stop when ctx ends; the event
// in hand is finished with a context that is not cancelled.
func startWorkerPool(ctx context.Context, wg *sync.WaitGroup, first *pipeline.EventQueue, ch <-chan pipeline.CardEvent, handle func(context.Context, *pipeline.CardEvent) error, n int, logger *zap.Logger) {
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				event, ok := first.Take(ctx, ch)
				if !ok {
					return
				}
				if err := handle(context.WithoutCancel(ctx), &event); err != nil {
					logger.Warn("worker error",
						zap.String("card_id", event.CardID),
						zap.String("type", event.Type),
						zap.Error(err),
					)
				}
			}
		}()
	}
}

// wsHubAdapter converts between executor.WSEvent and controlplane.WSEvent.
type wsHubAdapter struct {
	hub *controlplane.WSHub
}

func (a *wsHubAdapter) Broadcast(event *executor.WSEvent) {
	a.hub.Broadcast(&controlplane.WSEvent{Type: event.Type, CampaignID: event.CampaignID, CardID: event.CardID, Data: event.Data})
}

func (a *wsHubAdapter) BroadcastToCampaign(campaignID string, event *executor.WSEvent) {
	a.hub.BroadcastToCampaign(campaignID, &controlplane.WSEvent{Type: event.Type, CampaignID: event.CampaignID, CardID: event.CardID, Data: event.Data})
}

// watchRunningCampaigns reads the throttles and send windows of the running and
// paused campaigns every 2 s: it hands them to the throttle and the windows (so a
// change applies while the campaign runs, also when another engine made it)
// and keeps rate up to date with the running ones' combined ceiling under the link's cap
// (stagemetrics.CombinedRate). The SCP81 server (nil: none) learns which
// campaigns have ended.
func watchRunningCampaigns(ctx context.Context, database *gorm.DB, throttle *pipeline.Throttle, windows *pipeline.SendWindows, scp *scp81.Manager, rate *atomic.Int64, logger *zap.Logger) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	type row struct {
		ID         string
		Status     string
		Throttle   sql.NullInt64   `gorm:"column:throttle_sms_per_sec"`
		SendWindow json.RawMessage `gorm:"column:send_window"`
	}
	known := map[string]bool{}
	for {
		var rows []row
		asOf := time.Now()
		if err := database.WithContext(ctx).Model(&db.Campaign{}).Where("status IN ('running', 'paused')").
			Select("id", "status", "throttle_sms_per_sec", "send_window").Scan(&rows).Error; err != nil {
			if ctx.Err() == nil {
				logger.Warn("read the throttles of the running campaigns", zap.Error(err))
			}
		} else {
			var throttles []*int
			now := make(map[string]bool, len(rows))
			for _, r := range rows {
				perSec := 0
				if r.Throttle.Valid {
					perSec = int(r.Throttle.Int64)
				}
				if r.Status == "running" {
					throttles = append(throttles, &perSec)
				}
				throttle.Set(r.ID, perSec)
				w, err := pipeline.ParseSendWindow(r.SendWindow)
				if err != nil {
					logger.Warn("campaign send window unreadable, sending at any time", zap.String("campaign_id", r.ID), zap.Error(err))
				}
				windows.Set(r.ID, w)
				now[r.ID] = true
			}
			for id := range known {
				if !now[id] {
					throttle.Forget(id)
					windows.Forget(id)
				}
			}
			known = now
			if scp != nil {
				scp.KeepCampaigns(now, asOf)
			}
			rate.Store(stagemetrics.CappedRate(stagemetrics.CombinedRate(throttles), throttle.Cap()))
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
	}
}

// smscLink reports the gateway's bind to the API.
type smscLink struct {
	g    *transport.InProcessGateway
	gate *pipeline.SendGate
}

func (l smscLink) Info() controlplane.SMSCLinkInfo {
	c := l.g.Link()
	return controlplane.SMSCLinkInfo{Host: c.Host, Port: c.Port, SystemID: c.SystemID, SourceAddr: c.SourceAddr,
		Connections: c.Connections, WindowSize: c.WindowSize, TLS: c.TLS}
}
func (l smscLink) ActiveConnections() int { return l.g.ActiveConnections() }
func (l smscLink) WindowInUse() int64     { return l.g.WindowInUse() }
func (l smscLink) WindowCapacity() int64  { return l.g.WindowCapacity() }
func (l smscLink) HeldBy() string         { return l.gate.Reason() }
