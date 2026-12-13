// Package main provides the OTA Engine single-binary entry point that wires
// together the control plane API, campaign planner, card executor workers,
// and an in-process SMPP gateway connected via Go channels.
package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"github.com/idnteq/go-smsc/smpp"
	"ota-platform/internal/bootstrap"
	"ota-platform/internal/config"
	"ota-platform/internal/controlplane"
	"ota-platform/internal/db"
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
	if err := controlplane.ApplyStoredRetention(ctx, database); err != nil {
		logger.Warn("message retention not applied", zap.Error(err))
	}

	// 3. Pipeline bus (Go channels).
	bus := pipeline.NewBus()
	bus.RegisterMetrics()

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
	coordination := pgstore.NewCoordinationStore(database)
	leases := pgstore.NewLeaseStore(database)
	gwCoordination := pgstore.NewGatewayCoordinationStore(database)
	msisdnResolver := pgstore.NewMSISDNResolver(database)

	// 5. Channel producers.
	smsProducer := pipeline.NewSMSProducer(bus.SendSMSCh)
	logProducer := pipeline.NewLogProducer(bus.MessageLog)
	throttle := pipeline.NewThrottle()
	windows := pipeline.NewSendWindows()
	stateWriter := pipeline.NewChannelCardStateWriter(bus.CardStateCh)
	logProducer.RegisterDropMetric()

	// 6. WebSocket hub.
	wsHub := controlplane.NewWSHub(logger.Named("ws"))
	go wsHub.Run(runCtx)

	// 7. Executor.
	responseTimeout := time.Duration(envInt("ENGINE_RESPONSE_TIMEOUT_SEC", 120)) * time.Second
	cardWorker := executor.NewService(
		database,
		coordination,
		leases,
		responseTimeout,
		execKeys,
		cryptoProvider, // nil: software crypto with the unwrapped keys
		smsProducer, logProducer, bus.FollowUps, throttle, stateWriter,
		counterStore,
		&wsHubAdapter{hub: wsHub},
		logger.Named("executor"),
	)
	// SCP81 (enabled by SCP81_SOCKET_DIR): the admin server behind the
	// scp81-tlsd terminator; triggers go out as the command of scp81 campaigns.
	scpCfg, err := scp81.ConfigFromEnv()
	if err != nil {
		logger.Fatal("SCP81 configuration", zap.Error(err))
	}
	var scpMgr *scp81.Manager
	if scpCfg != nil {
		psk, err := keystore.BuildPSK(ksCfg, keyStore, logger.Named("psk"))
		if err != nil {
			logger.Fatal("SCP81 PSK provider", zap.Error(err))
		}
		scpMgr = scp81.NewManager(scpCfg, database, keyStore, psk, bus.FollowUps, logger.Named("scp81"))
		cardWorker.SetSCP81(scpMgr)
		go func() {
			if err := scpMgr.Run(runCtx); err != nil {
				logger.Error("SCP81 admin server stopped", zap.Error(err))
			}
		}()
	}
	cardWorker.SetSendWindows(windows)
	cardWorker.SetKeyRotator(keyrotation.New(keyStore, database))
	cardWorker.StartCacheSweeper(runCtx)
	go cardWorker.RunSweeper(runCtx, time.Duration(envInt("ENGINE_SWEEP_INTERVAL_SEC", 3))*time.Second)

	// 8. Planner.
	preloader := pgstore.NewBatchPreloader(database, counterStore, keyStore, cardWorker, logger.Named("preloader"))
	plannerSvc := planner.NewService(database, pipeline.NewPlannerPublisher(bus.ActivateCh), preloader, throttle, logger.Named("planner"))
	plannerSvc.SetSendWindows(windows)

	// 9. In-process SMPP gateway.
	sourceAddr, sourceTON, sourceNPI, err := transport.SourceAddress(config.GetEnv("SMPP_SOURCE_ADDR", ""),
		config.GetEnv("SMPP_SOURCE_ADDR_TON", ""), config.GetEnv("SMPP_SOURCE_ADDR_NPI", ""))
	if err != nil {
		logger.Fatal("SMPP source address", zap.Error(err))
	}
	smppCfg := smpp.Config{
		Host:           config.GetEnv("SMPP_HOST", "localhost"),
		Port:           config.GetEnvInt("SMPP_PORT", 2775),
		SystemID:       config.GetEnv("SMPP_SYSTEM_ID", "smppclient"),
		Password:       config.GetEnv("SMPP_PASSWORD", "password"),
		SourceAddr:     sourceAddr,
		SourceAddrTON:  sourceTON,
		SourceAddrNPI:  sourceNPI,
		EnquireLinkSec: config.GetEnvInt("SMPP_ENQUIRE_LINK_SEC", 30),
	}
	poolCfg := smpp.PoolConfig{
		Connections:      config.GetEnvInt("SMPP_CONNECTIONS", 5),
		WindowSize:       config.GetEnvInt("SMPP_WINDOW_SIZE", 10),
		DeliverWorkers:   config.GetEnvInt("SMPP_DELIVER_WORKERS", 32),
		DeliverQueueSize: config.GetEnvInt("SMPP_DELIVER_QUEUE_SIZE", 25000),
		SubmitTimeout:    time.Duration(config.GetEnvInt("SMPP_SUBMIT_TIMEOUT_SEC", 60)) * time.Second,
	}
	gateway := transport.NewInProcessGateway(smppCfg, poolCfg, bus, gwCoordination, msisdnResolver, logger.Named("gateway"))

	// The engine as a stage of the SMS chain: how full it is (pipeline_stage_*).
	var rateLimit atomic.Int64
	go watchRunningCampaigns(runCtx, database, throttle, windows, &rateLimit, logger.Named("throttle"))
	// Sending on the SMSC link: the switch in the database, held by the gate.
	linkGate := pipeline.NewLinkGate()
	cardWorker.SetLinkGate(linkGate)
	plannerSvc.SetLinkGate(linkGate)
	go controlplane.WatchSMSCLink(runCtx, database, linkGate, throttle, logger.Named("smsc-link"))
	queueDepth := func() int64 { return int64(len(bus.SendSMSCh)) + throttle.Queued() }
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
	api.SetThrottle(throttle)
	api.SetSendWindows(windows)
	api.SetCounterEvicter(counterStore)
	api.SetMetrics(metricsHandler)
	api.SetSMSCLink(smscLink{gateway}, linkGate, queueDepth)
	if scpMgr != nil {
		api.SetSCP81(scpMgr)
	}
	// Campaign globe: the projector of real campaigns and the simulator.
	sqlDB, err := database.DB()
	if err != nil {
		return fmt.Errorf("database handle: %w", err)
	}
	globe := geo.NewService(sqlDB, logger.Named("globe"))
	api.SetGeo(globe)
	go globe.Run(runCtx)

	// 11. Workers.
	var workers sync.WaitGroup
	go bus.FollowUps.Run(workersCtx)
	startWorkerPool(workersCtx, &workers, bus.FollowUps.C(), bus.ActivateCh, cardWorker, envInt("ENGINE_ACTIVATE_WORKERS", 64), logger.Named("activate-pool"))
	startWorkerPool(workersCtx, &workers, nil, bus.DLRCh, cardWorker, envInt("ENGINE_DLR_WORKERS", 128), logger.Named("dlr-pool"))
	startWorkerPool(workersCtx, &workers, nil, bus.MOCh, cardWorker, envInt("ENGINE_MO_WORKERS", 64), logger.Named("mo-pool"))
	for i := 0; i < envInt("ENGINE_GATEWAY_WORKERS", 32); i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			for {
				select {
				case msg := <-bus.SendSMSCh:
					if err := gateway.HandleSendSMS(context.WithoutCancel(workersCtx), msg); err != nil {
						logger.Warn("gateway send error", zap.Error(err))
					}
				case <-workersCtx.Done():
					return
				}
			}
		}()
	}

	// 12. Batched writers.
	var writers sync.WaitGroup
	stateWriterCfg := pgstore.DefaultCardStateWriterConfig()
	stateWriterCfg.OnFatal = func(err error) {
		// Fail-stop: the engine's memory has moved past what the database
		// holds. A restart resumes from the database, where every send
		// is stored before it left.
		logger.Fatal("card states cannot be stored, stopping", zap.Error(err))
	}
	for i := 0; i < envInt("ENGINE_STATE_WRITER_WORKERS", 4); i++ {
		writers.Add(1)
		go func() {
			defer writers.Done()
			pgstore.RunCardStateWriter(writersCtx, bus.CardStateCh, database, stateWriterCfg, logger.Named("card-state-writer"))
		}()
	}
	msgWriterCfg := pgstore.DefaultMessageWriterConfig()
	// One writer per message log channel (ENGINE_MSG_WRITER_WORKERS).
	for _, ch := range bus.MessageLog {
		writers.Add(1)
		go func() {
			defer writers.Done()
			pgstore.RunMessageWriter(writersCtx, ch, database, msgWriterCfg, logger.Named("message-writer"))
		}()
	}

	// 13. Campaign completion and scheduled starts.
	go runCompletionChecker(runCtx, database, wsHub, throttle, logger.Named("completion-checker"))
	go campaignSvc.RunScheduler(runCtx)

	// 13b. Restart: put the cards of running campaigns that were not sent yet
	// back in front of the planner. Cards waiting for an answer keep waiting.
	if err := pgstore.RecoverRunningCampaigns(runCtx, database, envInt("PLANNER_CLAIM_BATCH_SIZE", 5000), logger.Named("recovery")); err != nil {
		logger.Error("campaign recovery failed", zap.Error(err))
	}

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

	// 16. HTTP: one listener per address in OTA_API_ADDR (comma separated,
	// e.g. a loopback lab address and a private overlay address).
	addrs := strings.Split(config.GetEnv("OTA_API_ADDR", ":"+config.GetEnv("OTA_API_PORT", "8080")), ",")
	srv := &http.Server{
		Handler:      api.SetupRouter(),
		ReadTimeout:  30 * time.Second,
		WriteTimeout: 5 * time.Minute,
		IdleTimeout:  120 * time.Second,
	}
	errCh := make(chan error, len(addrs))
	for _, addr := range addrs {
		addr = strings.TrimSpace(addr)
		ln, err := listen(addr)
		if err != nil {
			return fmt.Errorf("listen %s: %w", addr, err)
		}
		logger.Info("OTA Engine listening", zap.String("addr", addr))
		go func() {
			if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
				errCh <- err
			}
		}()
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
	_ = gateway.Close() // no more receipts
	time.Sleep(500 * time.Millisecond)
	stopWorkers() // each worker finishes the event in hand
	workers.Wait()
	stopWriters() // drain the channels into Postgres
	writers.Wait()
	logger.Info("OTA Engine shutdown complete")
	return runErr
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
func startWorkerPool(ctx context.Context, wg *sync.WaitGroup, first, ch <-chan pipeline.CardEvent, worker *executor.Service, n int, logger *zap.Logger) {
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				var event pipeline.CardEvent
				select {
				case event = <-first:
				default:
					select {
					case event = <-first:
					case event = <-ch:
					case <-ctx.Done():
						return
					}
				}
				if err := worker.HandleCardEvent(context.WithoutCancel(ctx), &event); err != nil {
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

// runCompletionChecker closes running campaigns whose cards are all final:
// completed (all of them), failed (all of them) or completed_with_errors.
func runCompletionChecker(ctx context.Context, database *gorm.DB, wsHub *controlplane.WSHub, throttle *pipeline.Throttle, logger *zap.Logger) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
		var rows []db.CampaignStatsRow
		if err := database.WithContext(ctx).Raw(`
			SELECT * FROM campaign_stats
			WHERE campaign_id = ANY(ARRAY(SELECT id FROM campaigns WHERE status = 'running'))`).Scan(&rows).Error; err != nil {
			logger.Warn("completion check", zap.Error(err))
			continue
		}
		for _, st := range rows {
			if st.Total == 0 || st.Pending+st.Queued+st.InProgress > 0 {
				continue
			}
			final := "completed_with_errors"
			switch {
			case st.Completed == st.Total:
				final = "completed"
			case st.Completed == 0 && st.Failed > 0 && st.Unknown == 0:
				final = "failed"
			}
			res := database.WithContext(ctx).Model(&db.Campaign{}).
				Where("id = ? AND status = ?", st.CampaignID, "running").
				Updates(map[string]interface{}{"status": final, "completed_at": time.Now()})
			if res.Error != nil {
				logger.Warn("completion check: update campaign", zap.String("campaign_id", st.CampaignID.String()), zap.Error(res.Error))
				continue
			}
			if res.RowsAffected > 0 {
				throttle.Forget(st.CampaignID.String())
				logger.Info("campaign finished",
					zap.String("campaign_id", st.CampaignID.String()),
					zap.String("status", final),
					zap.Int64("completed", st.Completed),
					zap.Int64("failed", st.Failed),
					zap.Int64("unknown", st.Unknown),
				)
				wsHub.Broadcast(&controlplane.WSEvent{
					Type:       "campaign_completed",
					CampaignID: st.CampaignID.String(),
					Data:       map[string]interface{}{"status": final},
				})
			}
		}
	}
}

// watchRunningCampaigns reads the throttles and send windows of the running
// campaigns every 2 s: it hands them to the throttle and the windows (so a
// change applies while the campaign runs, also when another engine made it)
// and keeps rate up to date with their combined ceiling under the link's cap
// (stagemetrics.CombinedRate).
func watchRunningCampaigns(ctx context.Context, database *gorm.DB, throttle *pipeline.Throttle, windows *pipeline.SendWindows, rate *atomic.Int64, logger *zap.Logger) {
	ticker := time.NewTicker(2 * time.Second)
	defer ticker.Stop()
	type row struct {
		ID         string
		Throttle   sql.NullInt64   `gorm:"column:throttle_sms_per_sec"`
		SendWindow json.RawMessage `gorm:"column:send_window"`
	}
	running := map[string]bool{}
	for {
		var rows []row
		if err := database.WithContext(ctx).Model(&db.Campaign{}).Where("status = ?", "running").
			Select("id", "throttle_sms_per_sec", "send_window").Scan(&rows).Error; err != nil {
			if ctx.Err() == nil {
				logger.Warn("read the throttles of the running campaigns", zap.Error(err))
			}
		} else {
			throttles := make([]*int, len(rows))
			now := make(map[string]bool, len(rows))
			for i, r := range rows {
				perSec := 0
				if r.Throttle.Valid {
					perSec = int(r.Throttle.Int64)
					throttles[i] = &perSec
				}
				throttle.Set(r.ID, perSec)
				w, err := pipeline.ParseSendWindow(r.SendWindow)
				if err != nil {
					logger.Warn("campaign send window unreadable, sending at any time", zap.String("campaign_id", r.ID), zap.Error(err))
				}
				windows.Set(r.ID, w)
				now[r.ID] = true
			}
			for id := range running {
				if !now[id] {
					windows.Forget(id)
				}
			}
			running = now
			rate.Store(stagemetrics.CappedRate(stagemetrics.CombinedRate(throttles), throttle.Cap()))
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			return
		}
	}
}

func envInt(key string, fallback int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			return n
		}
	}
	return fallback
}

// smscLink reports the gateway's bind to the API.
type smscLink struct{ g *transport.InProcessGateway }

func (l smscLink) Info() controlplane.SMSCLinkInfo {
	c := l.g.Link()
	return controlplane.SMSCLinkInfo{Host: c.Host, Port: c.Port, SystemID: c.SystemID, SourceAddr: c.SourceAddr,
		Connections: c.Connections, WindowSize: c.WindowSize, TLS: c.TLS}
}
func (l smscLink) ActiveConnections() int { return l.g.ActiveConnections() }
func (l smscLink) WindowInUse() int64     { return l.g.WindowInUse() }
func (l smscLink) WindowCapacity() int64  { return l.g.WindowCapacity() }
