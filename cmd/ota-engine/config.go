package main

import (
	"os"
	"strings"
	"time"

	"github.com/idnteq/go-smsc/smpp"

	"ota-platform/internal/cluster"
	"ota-platform/internal/config"
	"ota-platform/internal/pgstore"
	"ota-platform/internal/pipeline"
	"ota-platform/internal/transport"
)

// engineConfig is what the engine reads from the environment at the start,
// apart from the key store (OTA_KEYSTORE_*), SCP81 (SCP81_*), the database
// (DATABASE_URL, DB_*) and the API (controlplane.NewAPI).
type engineConfig struct {
	apiAddrs []string // OTA_API_ADDR

	cluster *cluster.Config // nil: no other engines

	smpp smpp.Config
	pool smpp.PoolConfig

	bus         pipeline.BusConfig
	stateWriter pgstore.CardStateWriterConfig
	msgWriter   pgstore.MessageWriterConfig

	activateWorkers, dlrWorkers, moWorkers int

	responseTimeout time.Duration
	sweepInterval   time.Duration

	plannerPoll time.Duration
}

// loadConfig reads the engine's settings. The error names every variable that
// is missing or cannot be used.
func loadConfig() (engineConfig, error) {
	e := &config.Env{}
	e.Removed("OTA_API_PORT", "OTA_API_ADDR (e.g. :8080)")
	e.Removed("ENGINE_GATEWAY_WORKERS", "SMPP_WINDOW_SIZE: there is a sender for every place in the window")

	e.Removed("PLANNER_CLAIM_BATCH_SIZE", "ENGINE_CHANNEL_BUFFER")
	e.Removed("CAMPAIGN_SHARD_SIZE", "nothing: the engine keeps its cards in memory")

	cfg := engineConfig{
		cluster: cluster.ConfigFromEnv(e),
		smpp: smpp.Config{
			Host:           e.Required("SMPP_HOST"),
			Port:           e.Port("SMPP_PORT", 2775),
			SystemID:       e.Required("SMPP_SYSTEM_ID"),
			Password:       e.Required("SMPP_PASSWORD"),
			EnquireLinkSec: e.Int("SMPP_ENQUIRE_LINK_SEC", 30),
		},
		pool: smpp.PoolConfig{
			// For our own SMSC gateway, which keeps one session per system_id
			// and answers as soon as it has stored the message. For an
			// operator's SMSC see docs/tuning.md.
			Connections:      e.Int("SMPP_CONNECTIONS", 1),
			WindowSize:       e.Int("SMPP_WINDOW_SIZE", 100),
			DeliverWorkers:   e.Int("SMPP_DELIVER_WORKERS", 256),
			DeliverQueueSize: e.Int("SMPP_DELIVER_QUEUE_SIZE", 25000),
			SubmitTimeout:    e.Duration("SMPP_SUBMIT_TIMEOUT_SEC", 60, time.Second),
		},
		stateWriter: pgstore.CardStateWriterConfig{
			MaxBatch:      e.Int("ENGINE_STATE_WRITER_BATCH", 10000),
			FlushInterval: e.Duration("ENGINE_STATE_WRITER_FLUSH_MS", 2000, time.Millisecond),
			FailStop:      e.Duration("ENGINE_STATE_WRITER_FAILSTOP_SEC", 30, time.Second),
		},
		msgWriter: pgstore.MessageWriterConfig{
			MaxBatch:      e.Int("ENGINE_MSG_WRITER_BATCH", 10000),
			FlushInterval: e.Duration("ENGINE_MSG_WRITER_FLUSH_MS", 2000, time.Millisecond),
		},
		activateWorkers: e.Int("ENGINE_ACTIVATE_WORKERS", 192),
		dlrWorkers:      e.Int("ENGINE_DLR_WORKERS", 1024),
		moWorkers:       e.Int("ENGINE_MO_WORKERS", 1024),
		responseTimeout: e.Duration("ENGINE_RESPONSE_TIMEOUT_SEC", 120, time.Second),
		sweepInterval:   e.Duration("ENGINE_SWEEP_INTERVAL_SEC", 3, time.Second),
		plannerPoll:     e.Duration("PLANNER_POLL_INTERVAL_MS", 500, time.Millisecond),
	}
	// One listener per address, e.g. a loopback lab address and a private
	// overlay address.
	for _, a := range strings.Split(e.String("OTA_API_ADDR", ":8080"), ",") {
		cfg.apiAddrs = append(cfg.apiAddrs, strings.TrimSpace(a))
	}
	// The cards that wait between the planner and the workers have passed the
	// throttle, so a new rate cap does not hold them back: about a second's worth.
	// The writer channels get larger buffers to absorb bursts: each card
	// generates ~4 message log events and ~2 state changes.
	cfg.bus = pipeline.BusConfig{
		Events:         e.Int("ENGINE_CHANNEL_BUFFER", 2000),
		MessageLog:     e.Int("ENGINE_MSG_LOG_BUFFER", 100000),
		MessageLogOff:  e.Bool("ENGINE_MSG_LOG_DISABLED"),
		MessageWriters: e.Int("ENGINE_MSG_WRITER_WORKERS", 4),
		CardStates:     e.Int("ENGINE_CARD_STATE_BUFFER", 50000),
		StateWriters:   e.Int("ENGINE_STATE_WRITER_WORKERS", 4),
	}
	switch v := e.String("SMPP_VERSION", "5.0"); v {
	case "5.0": // the SMSC can tell how full it is
		cfg.smpp.InterfaceVersion = 0x50
	case "3.4":
		cfg.smpp.InterfaceVersion = 0x34
	default:
		e.Fail("SMPP_VERSION: %q, want 5.0 or 3.4", v)
	}
	if err := e.Err(); err != nil {
		return cfg, err
	}
	var err error
	cfg.smpp.SourceAddr, cfg.smpp.SourceAddrTON, cfg.smpp.SourceAddrNPI, err = transport.SourceAddress(
		os.Getenv("SMPP_SOURCE_ADDR"), os.Getenv("SMPP_SOURCE_ADDR_TON"), os.Getenv("SMPP_SOURCE_ADDR_NPI"))
	return cfg, err
}
