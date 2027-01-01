package executor

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/metric"
	"go.uber.org/zap"
	"golang.org/x/sync/singleflight"
	"gorm.io/gorm"

	"ota-platform/internal/db"
	"ota-platform/internal/execstate"
	"ota-platform/internal/keystore"
	"ota-platform/internal/msgid"
	"ota-platform/internal/pipeline"
	"ota-platform/internal/stagemetrics"
	"ota-platform/pkg/gsm0348"
	"ota-platform/pkg/hexutil"
	"ota-platform/pkg/smsframe"
)

// shardedCache is a fixed-shard concurrent map. O(1) lookups, no internal
// scanning — unlike sync.Map which periodically copies dirty→read under load.
const cacheShards = 256

type shardedCache[V any] struct {
	shards [cacheShards]cacheShard[V]
}

type cacheShard[V any] struct {
	mu sync.RWMutex
	m  map[string]V
}

func newShardedCache[V any]() *shardedCache[V] {
	c := &shardedCache[V]{}
	for i := range c.shards {
		c.shards[i].m = make(map[string]V)
	}
	return c
}

func (c *shardedCache[V]) shard(key string) *cacheShard[V] {
	h := fnv.New32a()
	h.Write([]byte(key))
	return &c.shards[h.Sum32()%cacheShards]
}

func (c *shardedCache[V]) Load(key string) (V, bool) {
	s := c.shard(key)
	s.mu.RLock()
	v, ok := s.m[key]
	s.mu.RUnlock()
	return v, ok
}

func (c *shardedCache[V]) Store(key string, value V) {
	s := c.shard(key)
	s.mu.Lock()
	s.m[key] = value
	s.mu.Unlock()
}

func (c *shardedCache[V]) Delete(key string) {
	s := c.shard(key)
	s.mu.Lock()
	delete(s.m, key)
	s.mu.Unlock()
}

// DeleteFunc deletes the entries whose key del names.
func (c *shardedCache[V]) DeleteFunc(del func(key string) bool) {
	for i := range c.shards {
		s := &c.shards[i]
		s.mu.Lock()
		maps.DeleteFunc(s.m, func(key string, _ V) bool { return del(key) })
		s.mu.Unlock()
	}
}

// CardWorker processes card events using the coordination store for
// hot state and PostgreSQL for durable state.
type CardWorker struct {
	db             *gorm.DB
	coord          CoordinationStore
	leases         LeaseStore // one campaign per card at a time; nil = no queueing
	keyStore       keystore.KeyStore
	cryptoProvider keystore.CryptoProvider // nil when using software crypto
	smsProducer    Producer                // publishes to send-sms channel
	logProducer    MessageLog              // publishes to message-log channel
	events         EventQueue              // the engine's own events: resends, next steps, timeouts, wake-ups
	link           *pipeline.LinkGate      // nil: always open
	windows        *pipeline.SendWindows   // nil: campaigns send at any time
	throttle       *pipeline.Throttle      // campaign throttles, shared with the planner
	cardState      CardStateWriter         // writes card state via batched channel writer
	counterStore   CounterStore            // process-local counter cache (zero DB during execution)
	wsHub          WSHub
	logger         *zap.Logger
	telemetry      *executorTelemetry
	stage          *stagemetrics.Recorder // how the SMS ended (receipts, PoRs, timeouts)

	// How long a card may wait for a delivery report or a PoR before it is
	// resent (attempts left) or failed.
	responseTimeout time.Duration
	receipts        *receiptChecks // nil: a receipt is overdue as soon as its time limit is over

	// Process-local campaign context cache. Campaign commands and params are
	// immutable during execution, so caching saves a lookup per card.
	campaignCache *sync.Map           // map[campaignID]*campaignExecutionContext
	campaignSF    *singleflight.Group // coalesces concurrent cache misses
	cacheHits     metric.Int64Counter
	cacheMisses   metric.Int64Counter

	// Process-local card key cache. Card keys (enc_key, auth_key, kek,
	// profile_id) are immutable — cache indefinitely to avoid repeated
	// DB reads (~200k reads eliminated per 200k-card campaign).
	cardKeyCache *shardedCache[*keystore.CardKeyMaterial]

	// refusals are the cards whose SMS the SMSC does not take at the moment
	// (back-pressure). Such a card waits instead of using up its attempts, for
	// at most refusedFor per attempt.
	refusals   *shardedCache[refusal]
	refusedFor time.Duration

	// scp81 connects SCP81 campaigns (campaign_type scp81) to the admin
	// server; nil when SCP81 is off.
	scp81 SCP81Hook

	// rotation builds and confirms the PUT KEY of key_rotation campaigns and
	// records the key checks; nil: key_rotation and key_check campaigns fail.
	rotation KeyRotator
}

// refusal is a card that waits because the SMSC refuses its SMS for now.
type refusal struct {
	campaignID string
	step       int
	since      time.Time
	wait       time.Duration // before the last try
}

const (
	defaultRefusedFor = 10 * time.Minute
	maxRefusedWait    = 30 * time.Second
)

// KeyRotator is the key store side of key_rotation and key_check campaigns
// (internal/keyrotation).
type KeyRotator interface {
	// PutKey builds the card's PUT KEY: pending key set toKVN replacing the
	// card's set fromKVN, ciphered with the KIK of fromKVN.
	PutKey(ctx context.Context, cardID string, fromKVN, toKVN byte) ([]byte, error)
	// Confirm checks the card's answer and activates the new key set;
	// problem says why the answer does not confirm it.
	Confirm(ctx context.Context, cardID string, toKVN byte, responseData []byte) (problem string, err error)
	// PendingKVN is the card's pending key set (kvn, or any when 0), if it
	// has one.
	PendingKVN(ctx context.Context, cardID string, kvn byte) (pending byte, ok bool, err error)
	// ProbeKeys are the KIc and KID of the card's pending set kvn.
	ProbeKeys(ctx context.Context, cardID string, kvn byte) (kic, kid []byte, err error)
	// Activate makes the pending set kvn the card's key set.
	Activate(ctx context.Context, cardID string, kvn byte, why string) error
	// KeepCurrent: the card's current keys work (rotation not applied when
	// it has a pending set).
	KeepCurrent(ctx context.Context, cardID string, pending bool, why string) error
	// NeedsAttention: neither the current nor the new keys work.
	NeedsAttention(ctx context.Context, cardID, why string) error
}

// SetKeyRotator enables key_rotation and key_check campaigns.
func (w *CardWorker) SetKeyRotator(r KeyRotator) { w.rotation = r }

// SCP81Hook is the admin server side of SCP81 campaigns. The executor sends
// the trigger SMS (SCP80, the campaign's application) like any command; the
// hook supplies its secured data and later reports the admin session as
// card.session_started / card.session_finished events.
type SCP81Hook interface {
	// PrepareTrigger returns the administration session triggering
	// parameters for the card and expects its connection; msgID is the
	// trigger MT, attempt counts from 0.
	PrepareTrigger(ctx context.Context, campaignID, cardID, msgID string, attempt int) ([]byte, error)
	// Admit takes a place for the card of a card.activate event, until done.
	// If there is none, the hook raises the event again when there is.
	Admit(ev pipeline.CardEvent) (done func(), ok bool)
	// Release drops the card's pending or open session of the campaign.
	Release(campaignID, cardID string)
}

// SetStageMetrics replaces the recorder of the stage outcomes (tests).
func (w *CardWorker) SetStageMetrics(r *stagemetrics.Recorder) { w.stage = r }

// SetSCP81 enables SCP81 campaigns.
func (w *CardWorker) SetSCP81(h SCP81Hook) { w.scp81 = h }

// SetLinkGate makes activations wait while sending on the SMSC link is off, and
// while there is no link.
func (w *CardWorker) SetLinkGate(g *pipeline.LinkGate) { w.link = g }

// SetSMSLocator makes the worker ask where an SMS is before it gives up waiting
// for the receipt. Call it before RunSweeper.
func (w *CardWorker) SetSMSLocator(l SMSLocator) {
	w.receipts = newReceiptChecks(l, w.responseTimeout, w.timeUp)
}

// WaitingForPhone counts, by campaign, the cards whose SMS the SMSC keeps because
// the phone could not be reached.
func (w *CardWorker) WaitingForPhone() map[string]int {
	if w.receipts == nil {
		return nil
	}
	return w.receipts.waitingForPhone()
}

// SetSendWindows makes a campaign's activations wait outside its send window.
func (w *CardWorker) SetSendWindows(s *pipeline.SendWindows) { w.windows = s }

// keyRotationType and keyCheckType are the campaign types of a key rotation
// and a key check (keyrotation.CampaignType, keyrotation.CheckType).
const (
	keyRotationType = "key_rotation"
	keyCheckType    = "key_check"
)

// checkScript is the harmless command of a key check: SELECT MF without
// response data. Whatever status word the card answers, a PoR with status 00
// shows that the card verified the command with the keys it was secured with.
var checkScript = []byte{0x00, 0xA4, 0x00, 0x0C, 0x02, 0x3F, 0x00}

// withCheckSteps adds the key check steps to the commands of a key_rotation
// campaign (PUT KEY, then a check with the new keys, then with the current
// ones) and a key_check campaign (its one command becomes the check with the
// new keys, then the current ones).
func withCheckSteps(commands []execstate.CampaignCommandCache, campaignType string) []execstate.CampaignCommandCache {
	if len(commands) == 0 || campaignType != keyRotationType && campaignType != keyCheckType {
		return commands
	}
	base := commands[0]
	base.Script, base.ExpectResponse = checkScript, true
	out := []execstate.CampaignCommandCache{commands[0]}
	if campaignType == keyCheckType {
		out = nil
	}
	for _, check := range []string{execstate.CheckNew, execstate.CheckCurrent} {
		c := base
		c.Sequence, c.Check = len(out)+1, check
		out = append(out, c)
	}
	return out
}

// linkRecheck is how often a held activation looks at the link again.
const linkRecheck = 2 * time.Second

type campaignExecutionContext struct {
	commands      []execstate.CampaignCommandCache
	commandByStep map[int]*execstate.CampaignCommandCache
	params        *execstate.CampaignParams
	cachedAt      time.Time // for TTL-based eviction
}

const campaignCacheTTL = 1 * time.Hour

// NewCardWorker creates a new CardWorker.
func NewCardWorker(database *gorm.DB, coord CoordinationStore, leases LeaseStore, responseTimeout time.Duration, ks keystore.KeyStore, cp keystore.CryptoProvider, smsProducer Producer, logProducer MessageLog, events EventQueue, throttle *pipeline.Throttle, cardState CardStateWriter, counterStore CounterStore, wsHub WSHub, logger *zap.Logger) *CardWorker {
	meter := otel.Meter("card-executor")
	cacheHits, err := meter.Int64Counter("ota.executor.campaign_cache_hits",
		metric.WithDescription("Process-local campaign context cache hits"),
	)
	if err != nil {
		logger.Warn("create campaign_cache_hits metric", zap.Error(err))
	}
	cacheMisses, err := meter.Int64Counter("ota.executor.campaign_cache_misses",
		metric.WithDescription("Process-local campaign context cache misses"),
	)
	if err != nil {
		logger.Warn("create campaign_cache_misses metric", zap.Error(err))
	}

	stage, err := stagemetrics.New(otel.Meter("ota-engine-stage"))
	if err != nil {
		logger.Warn("create stage metrics", zap.Error(err))
	}

	return &CardWorker{
		stage:           stage,
		db:              database,
		coord:           coord,
		leases:          leases,
		responseTimeout: responseTimeout,
		keyStore:        ks,
		cryptoProvider:  cp,
		smsProducer:     smsProducer,
		logProducer:     logProducer,
		events:          events,
		throttle:        throttle,
		cardState:       cardState,
		counterStore:    counterStore,
		wsHub:           wsHub,
		logger:          logger,
		telemetry:       newExecutorTelemetry(logger),
		campaignCache:   &sync.Map{},
		campaignSF:      &singleflight.Group{},
		cacheHits:       cacheHits,
		cacheMisses:     cacheMisses,
		cardKeyCache:    newShardedCache[*keystore.CardKeyMaterial](),
		refusals:        newShardedCache[refusal](),
		refusedFor:      defaultRefusedFor,
	}
}

// cardLocks serialises the handling of events of the same card.
var cardLocks [4096]sync.Mutex

func lockCard(cardID string) func() {
	h := fnv.New32a()
	h.Write([]byte(cardID))
	m := &cardLocks[h.Sum32()%uint32(len(cardLocks))]
	m.Lock()
	return m.Unlock
}

// HandleCardEvent processes a card event from the engine's channels. Events
// of one card are handled one at a time; an SMS the event sends is handed to
// the gateway after that (sendSMS).
func (w *CardWorker) HandleCardEvent(ctx context.Context, event *pipeline.CardEvent) error {
	ctx, span, started := w.telemetry.startEvent(ctx, event.Type, event.CampaignID, event.CardID, event.Step)
	var handleErr error
	defer func() {
		w.telemetry.finishEvent(ctx, span, started, event.Type, handleErr)
	}()

	// Sending switched off, or no link: the activation waits, the card is not
	// touched.
	if event.Type == "card.activate" && w.link.Closed() {
		event.Held = true
		w.events.Push(*event, time.Now().Add(linkRecheck))
		return nil
	}
	// Outside the campaign's send window: the activation waits for it.
	if event.Type == "card.activate" {
		if closed, until := w.windows.Closed(event.CampaignID); closed {
			event.Held = true
			w.events.Push(*event, until)
			return nil
		}
	}

	leave, mine := w.enter(event.CardID)
	if event.Taken != nil {
		event.Taken <- mine
	}
	if !mine {
		// Its new owner has what is stored of the card and goes on from there:
		// cards to send, and answers that do not come.
		w.logger.Debug("the card belongs to another engine", zap.String("type", event.Type), zap.String("card_id", event.CardID))
		return nil
	}

	var out *outgoingSMS
	unlock := lockCard(event.CardID)
	if handleErr = w.applyStored(ctx, event.CardID); handleErr != nil {
		unlock()
		leave()
		if event.Type != "card.stored" { // the sweeper sends that one again
			again := *event
			again.Taken = nil
			w.events.Push(again, time.Now().Add(linkRecheck))
		}
		return handleErr
	}
	switch event.Type {
	case "card.stored": // only for applyStored
	case "card.activate":
		out, handleErr = w.handleActivate(ctx, event)
	case "card.dlr_received":
		handleErr = w.handleDLR(ctx, event)
	case "card.mo_received":
		handleErr = w.handleMO(ctx, event)
	case "card.response_timeout":
		handleErr = w.handleTimeout(ctx, event)
	case "card.session_started":
		handleErr = w.handleSessionStarted(ctx, event)
	case "card.session_finished":
		handleErr = w.handleSessionFinished(ctx, event)
	default:
		w.logger.Warn("unknown event type", zap.String("type", event.Type))
	}
	unlock()
	leave() // the SMS is stored: it can go out while the card changes its engine
	if out != nil {
		handleErr = w.sendSMS(ctx, event, out)
	}
	return handleErr
}

func (w *CardWorker) enter(cardID string) (leave func(), mine bool) {
	if w.leases == nil {
		return func() {}, true
	}
	return w.leases.Enter(cardID)
}

// outgoingSMS is an SMS that handleActivate prepared and stored as sent.
type outgoingSMS struct {
	msg        pipeline.SendSMSMessage
	counterHex string
}

// sendSMS hands a prepared SMS to the gateway, without the card's lock. While
// the SMSC is slow the SMS channel is full and this waits. Receipts of the
// card, or of any card under the same lock stripe, must not wait with it:
// they would back up into go-smsc, whose read loop then stops reading the
// submit_sm_resp the gateway waits for, and nothing would move again.
func (w *CardWorker) sendSMS(ctx context.Context, event *pipeline.CardEvent, out *outgoingSMS) error {
	opStart := time.Now()
	if err := w.smsProducer.Publish(ctx, out.msg); err != nil {
		leave, mine := w.enter(event.CardID)
		if !mine {
			return err // its new owner sends the packet again when no answer comes
		}
		defer leave()
		defer lockCard(event.CardID)()
		w.logEvent(ctx, messageEvent(event, out.msg.MsgID, pipeline.EventNotSent, "send_failed", err.Error()))
		if st, gerr := w.coord.GetCardState(ctx, event.CampaignID, event.CardID); gerr != nil || st == nil ||
			st.LastMsgID != out.msg.MsgID || st.Status != "awaiting_dlr" {
			return gerr // the card moved on meanwhile
		}
		w.stage.Count(ctx, stagemetrics.Failed)
		return w.retryOrFail(ctx, event.CampaignID, event.CardID, "could not hand the SMS to the gateway: "+err.Error(), false, sentOrLost)
	}
	w.telemetry.recordOp(ctx, "activate", "send_sms", time.Since(opStart))
	w.logger.Info("sent OTA command",
		zap.String("campaign_id", event.CampaignID),
		zap.String("card_id", event.CardID),
		zap.String("msisdn", out.msg.MSISDN),
		zap.Int("step", event.Step),
		zap.Int("attempt", event.RetryCount+1),
		zap.Int("parts", len(out.msg.Parts)),
		zap.String("msg_id", out.msg.MsgID),
		zap.String("counter", out.counterHex),
	)
	return nil
}

// handleActivate builds the OTA command for the given card step and stores the
// card as sent; the caller hands the returned SMS to the gateway.
func (w *CardWorker) handleActivate(ctx context.Context, event *pipeline.CardEvent) (out *outgoingSMS, err error) {
	// 1. Only running campaigns send. Paused cards stay pending/queued; resume
	// starts them again.
	opStart := time.Now()
	status, err := w.coord.GetCampaignStatus(ctx, event.CampaignID)
	w.telemetry.recordOp(ctx, "activate", "campaign_status", time.Since(opStart))
	if err != nil {
		return nil, fmt.Errorf("get campaign status: %w", err)
	}
	if status != "running" {
		w.InvalidateCampaignCache(event.CampaignID)
		w.logger.Debug("skipping activate for non-running campaign",
			zap.String("campaign_id", event.CampaignID),
			zap.String("status", status),
		)
		return nil, nil
	}
	if event.Held {
		// It waited past its place in the rate, with many others: it gets a new one.
		again := *event
		again.Held, again.Taken = false, nil
		w.queueActivation(ctx, 0, again)
		return nil, nil
	}

	// 2. Campaign context and the command for this step.
	opStart = time.Now()
	campaignCtx, err := w.loadCampaignContext(ctx, event.CampaignID)
	w.telemetry.recordOp(ctx, "activate", "load_campaign_ctx", time.Since(opStart))
	if err != nil {
		return nil, fmt.Errorf("load campaign context: %w", err)
	}
	cmd := campaignCtx.commandByStep[event.Step]
	if cmd == nil {
		return nil, fmt.Errorf("no command found at sequence %d for campaign %s", event.Step, event.CampaignID)
	}

	// 3. The card's state in this campaign. Final cards and exchanges already
	// under way (a repeated activation, e.g. after recovery) are left alone.
	prev, err := w.coord.GetCardState(ctx, event.CampaignID, event.CardID)
	if err != nil {
		return nil, fmt.Errorf("get card state: %w", err)
	}
	if prev == nil || isFinal(prev.Status) {
		return nil, nil
	}
	if isAwaiting(prev.Status) && prev.CurrentStep == event.Step && prev.RetryCount == event.RetryCount {
		return nil, nil
	}
	if event.Step < prev.CurrentStep || event.Step == prev.CurrentStep && event.RetryCount < prev.RetryCount {
		return nil, nil // the card moved on, e.g. its answer came before this resend
	}

	// 4. One campaign at a time per card: take the card or queue.
	if w.leases != nil {
		acquired, holder, err := w.leases.Acquire(ctx, event.CardID, event.CampaignID)
		if err != nil {
			return nil, fmt.Errorf("card lease: %w", err)
		}
		if !acquired {
			if prev.Status != "queued" {
				queued := execstate.CardState{CurrentStep: event.Step, Status: "queued", RetryCount: event.RetryCount,
					Counter: prev.Counter, MayHaveRun: prev.MayHaveRun}
				if err := w.transition(ctx, event.CampaignID, event.CardID, prev, queued,
					"waiting for campaign "+holder, time.Now(), nil); err != nil {
					return nil, err
				}
				w.broadcastCard(event.CampaignID, event.CardID, map[string]interface{}{"status": "queued"})
			}
			w.logger.Info("card busy in another campaign, queued",
				zap.String("campaign_id", event.CampaignID),
				zap.String("card_id", event.CardID),
				zap.String("holder_campaign_id", holder),
			)
			return nil, nil
		}
	}

	// 5. Card keys (cached process-locally; immutable per card).
	opStart = time.Now()
	cardKeys, err := w.loadCardKeys(ctx, event.CardID)
	w.telemetry.recordOp(ctx, "activate", "load_card_keys", time.Since(opStart))
	if err != nil {
		return nil, fmt.Errorf("get card keys: %w", err)
	}

	// 5b. Key rotations and checks need the key store side. A check with
	// the new keys needs a pending key set; without one the card goes on to
	// the check with its current keys.
	if (campaignCtx.params.CampaignType == keyRotationType || campaignCtx.params.CampaignType == keyCheckType) && w.rotation == nil {
		return nil, w.finish(ctx, event.CampaignID, event.CardID, prev, "failed", event.Step, event.RetryCount, "",
			"key rotation is not enabled on this engine")
	}
	kvn := cardKeys.KVN
	if cmd.Check == execstate.CheckNew {
		pending, ok, err := w.checkKVN(ctx, campaignCtx.params, event.CardID)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, w.toStep(ctx, event.CampaignID, event.CardID, prev, event.Step+1, "no new keys to check; checking the current ones")
		}
		kvn = pending
	}

	// 6. Counter value. The first send of a step takes the next one. A resend
	// keeps it and so is the same packet: a card that already processed it
	// refuses it (TS 102 225 5.1.4) instead of running the command twice. An
	// SCP81 trigger only makes the card connect, and each one is new.
	campaignParams := campaignCtx.params
	if campaignParams.CampaignType == "scp81" && w.scp81 != nil {
		done, ok := w.scp81.Admit(*event)
		if !ok {
			return nil, nil // it waits, nothing stored and no counter used
		}
		defer func() {
			done()
			if out == nil { // no trigger goes out
				w.scp81.Release(event.CampaignID, event.CardID)
			}
		}()
	}
	var counterVal int64
	var mayHaveRun []string
	if campaignParams.CampaignType != "scp81" {
		counterVal, mayHaveRun = prev.Counter, prev.MayHaveRun
	}
	if counterVal == 0 {
		counterVal, err = w.counterStore.IncrCounter(ctx, event.CardID, cmd.ApplicationID)
		if err != nil {
			return nil, fmt.Errorf("incr counter: %w", err)
		}
	}
	counter := [5]byte(counterBytes(counterVal))

	// 7. Secured packet. For an SCP81 campaign the secured data is the
	// card's administration session trigger.
	msgID := msgid.New()
	userData := cmd.Script
	if campaignParams.CampaignType == "scp81" {
		if w.scp81 == nil {
			return nil, w.finish(ctx, event.CampaignID, event.CardID, prev, "failed", event.Step, event.RetryCount, "",
				"SCP81 is not enabled on this engine")
		}
		trig, err := w.scp81.PrepareTrigger(ctx, event.CampaignID, event.CardID, msgID, event.RetryCount)
		if err != nil {
			return nil, w.finish(ctx, event.CampaignID, event.CardID, prev, "failed", event.Step, event.RetryCount, "",
				fmt.Sprintf("cannot build the SCP81 trigger: %v", err))
		}
		userData = trig
	}
	if campaignParams.CampaignType == keyRotationType && cmd.Check == "" {
		putKey, err := w.rotation.PutKey(ctx, event.CardID, cardKeys.KVN, byte(campaignParams.ToKVN))
		if err != nil {
			return nil, w.finish(ctx, event.CampaignID, event.CardID, prev, "failed", event.Step, event.RetryCount, "",
				fmt.Sprintf("cannot build the PUT KEY: %v", err))
		}
		userData = putKey // the key values in it are ciphered with the KIK
	}
	secProfile := buildSecProfile(cmd, kvn)
	var tar [3]byte
	copy(tar[:], cmd.TAR)
	input := &gsm0348.CommandPacketInput{TAR: tar, Counter: counter, UserData: userData}
	if w.cryptoProvider != nil {
		input.CryptoProvider = w.cryptoProvider
		input.CardID = event.CardID
	} else {
		kic, kid, wipe, err := w.stepKeys(ctx, cmd, event.CardID, cardKeys, kvn)
		if err != nil {
			return nil, w.finish(ctx, event.CampaignID, event.CardID, prev, "failed", event.Step, event.RetryCount, "", err.Error())
		}
		defer wipe()
		input.CipheringKey = kic
		input.SigningKey = kid
	}
	opStart = time.Now()
	packet, err := secProfile.BuildCommandPacket(input)
	w.telemetry.recordOp(ctx, "activate", "build_packet", time.Since(opStart))
	if err != nil {
		return nil, w.finish(ctx, event.CampaignID, event.CardID, prev, "failed", event.Step, event.RetryCount, "",
			fmt.Sprintf("cannot build the secured packet: %v", err))
	}

	// 8. SMS framing from the card profile.
	profile, err := w.loadProfileCached(ctx, cardKeys.ProfileID)
	if err != nil {
		return nil, fmt.Errorf("load profile: %w", err)
	}
	maxConcat := profile.MaxConcatSMS
	if campaignParams.MaxConcatOverride != nil {
		maxConcat = *campaignParams.MaxConcatOverride
	}
	parts, err := smsframe.SplitForConcat(packet, profile.BufferSize, maxConcat)
	if err != nil {
		return nil, w.finish(ctx, event.CampaignID, event.CardID, prev, "failed", event.Step, event.RetryCount, "",
			fmt.Sprintf("the command does not fit in %d SMS: %v", maxConcat, err))
	}
	w.throttle.SetParts(event.CampaignID, event.Step, len(parts))

	// 9. Store the send before the SMS leaves (recordSend), so that the
	// report and the PoR find the card waiting, also after a restart.
	now := time.Now().UTC()
	if err := w.recordSend(ctx, event.CampaignID, event.CardID, prev, execstate.CardState{
		CurrentStep: event.Step,
		Status:      "awaiting_dlr",
		RetryCount:  event.RetryCount,
		LastMsgID:   msgID,
		LastEventID: event.EventID,
		Counter:     counterVal,
		MayHaveRun:  mayHaveRun,
	}, now); errors.Is(err, pipeline.ErrCampaignEnded) {
		return nil, nil // aborted meanwhile: nothing was stored, so nothing is sent
	} else if err != nil {
		return nil, err
	}

	made := pipeline.MessageEvent{
		MessageID:      msgID,
		CampaignID:     event.CampaignID,
		CardID:         event.CardID,
		Event:          pipeline.EventMade,
		At:             now,
		Direction:      "MT",
		RawPayload:     userData,
		SecuredPayload: packet,
		CounterHex:     hex.EncodeToString(counter[:]),
		MSISDN:         cardKeys.MSISDN,
		Status:         "sent",
	}
	smsParts := make([]pipeline.SMSPart, len(parts))
	for i, p := range parts {
		smsParts[i] = pipeline.SMSPart{Sequence: i + 1, Total: len(parts), Payload: p}
	}
	smsMsg := pipeline.SendSMSMessage{
		MsgID:      msgID,
		CampaignID: event.CampaignID,
		CardID:     event.CardID,
		MSISDN:     cardKeys.MSISDN,
		TON:        1, // international
		NPI:        1, // ISDN/telephone
		DataCoding: byte(profile.DCS),
		ProtocolID: byte(profile.PID),
		ESMClass:   0x40, // UDHI
		Parts:      smsParts,
	}

	// The message is logged before it leaves, so before any other event of it.
	opStart = time.Now()
	w.logEvent(ctx, made)
	w.telemetry.recordOp(ctx, "activate", "log", time.Since(opStart))

	w.broadcastCard(event.CampaignID, event.CardID, map[string]interface{}{
		"status": "awaiting_dlr", "current_step": event.Step, "msg_id": msgID, "msisdn": cardKeys.MSISDN,
	})
	return &outgoingSMS{msg: smsMsg, counterHex: made.CounterHex}, nil
}

// handleDLR processes a delivery report for the card's last MT and then the
// card's PoR when the report carries one (SMS-DELIVER-REPORT user data).
func (w *CardWorker) handleDLR(ctx context.Context, event *pipeline.CardEvent) error {
	if err := w.handleReceipt(ctx, event); err != nil {
		return err
	}
	if !event.HasPoR || event.PayloadHex == "" {
		return nil
	}
	por := *event
	por.Type = "card.mo_received"
	por.Transport = "deliver_report"
	return w.handleMO(ctx, &por)
}

// handleReceipt applies the delivery report itself.
func (w *CardWorker) handleReceipt(ctx context.Context, event *pipeline.CardEvent) error {
	opStart := time.Now()
	state, err := w.coord.GetCardState(ctx, event.CampaignID, event.CardID)
	w.telemetry.recordOp(ctx, "dlr", "get_state", time.Since(opStart))
	if err != nil {
		return fmt.Errorf("get card state: %w", err)
	}

	// The report is logged in any case.
	receipt := messageEvent(event, event.MsgID, pipeline.EventReceipt, "", "")
	receipt.DLRStatus, receipt.ServingNode = event.DLRStatus, event.ServingNode
	receipt.DeliverReport = mustHex(event.DeliverReportHex)
	if event.DLRStatus != "DELIVRD" {
		text := dlrErrorText(event)
		receipt.Error = &text
	}
	if !event.Stored {
		w.logEvent(ctx, receipt)
	}
	w.broadcastCard(event.CampaignID, event.CardID, map[string]interface{}{
		"msg_id": event.MsgID, "dlr_status": event.DLRStatus,
	})

	if state != nil && slices.Contains(state.MayHaveRun, event.MsgID) {
		// An earlier attempt's report. It did not reach the card after all.
		if pipeline.NotDelivered(event.DLRStatus) && !event.HasPoR {
			next := *state
			next.MayHaveRun = without(state.MayHaveRun, event.MsgID)
			return w.transition(ctx, event.CampaignID, event.CardID, state, next, dlrErrorText(event), time.Now(), nil)
		}
		return nil
	}
	if state == nil || event.MsgID != state.LastMsgID || state.Status != "awaiting_dlr" {
		// An older attempt's report, or the PoR already moved the card on.
		return nil
	}
	if status, err := w.coord.GetCampaignStatus(ctx, event.CampaignID); err == nil && status == "aborted" {
		return nil
	}

	delivered := event.DLRStatus == "DELIVRD"
	if !delivered && event.HasPoR {
		// The handset's report carries the card's response packet: that PoR
		// (a separate event) says what happened.
		return nil
	}
	unknown := !delivered && !pipeline.NotDelivered(event.DLRStatus)
	if delivered || unknown {
		campaignCtx, err := w.loadCampaignContext(ctx, event.CampaignID)
		if err != nil {
			return fmt.Errorf("load campaign context: %w", err)
		}
		cmd := campaignCtx.commandByStep[state.CurrentStep]
		// With an unknown outcome the card's answer or its admin session can
		// still come, and it settles the question.
		if cmd != nil && cmd.ExpectResponse {
			next := *state
			next.Status = "awaiting_por"
			note := ""
			if unknown {
				note = dlrErrorText(event) + "; waiting for the card's answer"
			}
			if err := w.transition(ctx, event.CampaignID, event.CardID, state, next, note, time.Now(), nil); err != nil {
				return err
			}
			w.broadcastCard(event.CampaignID, event.CardID, map[string]interface{}{"status": "awaiting_por"})
			return nil
		}
		if cmd != nil && campaignCtx.params.CampaignType == "scp81" {
			if delivered {
				w.stage.Count(ctx, stagemetrics.Delivered)
			} else {
				w.stage.Count(ctx, stagemetrics.Failed)
			}
			return w.awaitSession(ctx, event.CampaignID, event.CardID, state)
		}
		if delivered {
			if event.HasPoR {
				return nil // the card's answer, handled next, can still refuse the command
			}
			w.stage.Count(ctx, stagemetrics.Delivered)
			return w.advanceOrComplete(ctx, event.CampaignID, event.CardID, state, campaignCtx.commands, nil)
		}
	}
	if !submitStatus(event.DLRStatus) {
		// A failed submit was counted when it failed.
		outcome := stagemetrics.Failed
		if !unknown {
			outcome = stagemetrics.ReceiptOutcome(event.MAPError)
		}
		w.stage.Count(ctx, outcome)
	}
	reason := "dlr_failure"
	if unknown {
		reason = "dlr_unknown"
	}
	w.telemetry.recordRetry(ctx, reason)
	held := sentOrLost
	switch {
	case event.NoLink:
		held = noLink
	case event.Backpressure:
		held = refusedForNow
	}
	return w.retryOrFail(ctx, event.CampaignID, event.CardID, dlrErrorText(event), unknown, held)
}

// submitStatus reports whether a receipt status stands for a submit that
// failed (the transport made the event, no SMSC sent a receipt).
func submitStatus(status string) bool {
	switch status {
	case pipeline.DLRFailedSubmit, pipeline.DLRFailedPartialSubmit, pipeline.DLRUnansweredSubmit:
		return true
	}
	return false
}

// dlrErrorText explains a receipt that does not confirm the delivery.
func dlrErrorText(event *pipeline.CardEvent) string {
	if event.Stored {
		return event.ErrorCode
	}
	var b strings.Builder
	switch {
	case event.NoLink:
		return "the message was not sent: there is no link to the SMSC"
	case event.DLRStatus == pipeline.DLRFailedSubmit:
		b.WriteString("the SMSC refused the message")
	case event.DLRStatus == pipeline.DLRFailedPartialSubmit:
		b.WriteString("the SMSC did not accept every part of the message")
	case event.DLRStatus == pipeline.DLRUnansweredSubmit:
		b.WriteString("the SMSC did not say whether it accepted the message")
	case pipeline.NotDelivered(event.DLRStatus):
		b.WriteString("not delivered (" + event.DLRStatus + ")")
	default:
		b.WriteString("the network does not know whether the message was delivered (" + event.DLRStatus + ")")
	}
	if event.ErrorCode != "" && event.ErrorCode != "000" {
		b.WriteString(", error " + event.ErrorCode)
	}
	if event.DeliverReportHex != "" {
		if rep, err := smsframe.ParseDeliverReport(mustHex(event.DeliverReportHex), event.DLRStatus != "DELIVRD"); err == nil && rep.Error {
			fmt.Fprintf(&b, "; the handset reported TP-FCS %02X (%s)", rep.FCS, smsframe.FCSText(rep.FCS))
		}
	}
	return b.String()
}

func mustHex(s string) []byte {
	b, _ := hex.DecodeString(s)
	return b
}

// handleMO processes a response packet from the card: an SMS-SUBMIT from
// the card or the user data of the handset's SMS-DELIVER-REPORT.
func (w *CardWorker) handleMO(ctx context.Context, event *pipeline.CardEvent) error {
	payload, err := hexutil.Decode(event.PayloadHex)
	if err != nil {
		return fmt.Errorf("decode MO payload hex: %w", err)
	}
	transport := event.Transport
	if transport == "" {
		transport = "mo_sms"
	}
	moID := msgid.New()
	mo := pipeline.MessageEvent{
		MessageID:  moID,
		CampaignID: event.CampaignID,
		CardID:     event.CardID,
		Event:      pipeline.EventMade,
		At:         time.Now().UTC(),
		Direction:  "MO",
		RawPayload: payload,
		MSISDN:     event.SourceMSISDN,
		Transport:  transport,
	}
	logMO := func(status, errText string) {
		mo.Status = status
		if errText != "" {
			mo.Error = &errText
		}
		w.logEvent(ctx, mo)
	}

	if event.CampaignID == "" {
		logMO("unsolicited", "no campaign is exchanging with this card")
		return nil
	}
	state, err := w.coord.GetCardState(ctx, event.CampaignID, event.CardID)
	if err != nil {
		return fmt.Errorf("get card state: %w", err)
	}
	if state == nil {
		logMO("unsolicited", "the card is not in this campaign")
		return nil
	}
	mtID := event.MsgID
	if mtID == "" {
		mtID = state.LastMsgID
	}
	mo.MTID = mtID
	stale := func() error {
		logMO("stale", "answer to an earlier message")
		return nil
	}
	// A card about to be sent the same packet again can still answer the copy
	// it has.
	waiting := isAwaiting(state.Status)
	if !waiting && (isFinal(state.Status) || state.Counter == 0) {
		return stale()
	}
	if len(payload) == 0 {
		// A report without user data (e.g. an RP-ACK whose TP-UD is empty
		// because the PoR goes by SMS-SUBMIT, SPI2 b6) carries no response
		// packet: nothing to decode, the card is not failed for it.
		logMO("empty", "no response packet")
		return nil
	}

	campaignCtx, err := w.loadCampaignContext(ctx, event.CampaignID)
	if err != nil {
		return fmt.Errorf("load campaign context: %w", err)
	}
	cmd := campaignCtx.commandByStep[state.CurrentStep]
	if cmd == nil {
		return fmt.Errorf("no command found at sequence %d for campaign %s", state.CurrentStep, event.CampaignID)
	}
	cardKeys, err := w.loadCardKeys(ctx, event.CardID)
	if err != nil {
		return fmt.Errorf("get card keys: %w", err)
	}

	kvn := cardKeys.KVN
	if cmd.Check == execstate.CheckNew {
		pending, ok, err := w.checkKVN(ctx, campaignCtx.params, event.CardID)
		if err != nil {
			return err
		}
		if ok {
			kvn = pending
		}
	}
	kic, kid, wipe, err := w.stepKeys(ctx, cmd, event.CardID, cardKeys, kvn)
	if err != nil {
		return w.finish(ctx, event.CampaignID, event.CardID, state, "failed", state.CurrentStep, state.RetryCount, state.LastMsgID, err.Error())
	}
	defer wipe()
	opStart := time.Now()
	resp, err := buildSecProfile(cmd, kvn).ParseResponsePacket(payload, kic, kid)
	w.telemetry.recordOp(ctx, "mo", "parse_response", time.Since(opStart))
	// The answer to an earlier attempt of this step counts: the attempts are
	// the same packet, and the answer repeats its counter. The answer to
	// another step does not.
	sameCounter := err == nil && bytes.Equal(resp.Counter[:], counterBytes(state.Counter))
	if !sameCounter && (mtID != state.LastMsgID || event.MsgID == "" && err == nil && counterKnown(resp)) {
		return stale()
	}
	if !waiting && (!sameCounter || campaignCtx.params.CampaignType == "scp81") {
		return stale()
	}
	if err != nil {
		errText := fmt.Sprintf("the card answered, but the answer could not be decoded: %v", err)
		logMO("undecodable", errText)
		w.stage.Count(ctx, stagemetrics.Delivered) // the card answered
		answer := messageEvent(event, mtID, pipeline.EventAnswer, "failed", errText)
		answer.MOID = moID
		w.storeEvent(ctx, answer)
		return w.applyAnswer(ctx, event, state, campaignCtx, cmd, kvn, nil, errText)
	}
	if !bytes.Equal(resp.TAR[:], cmd.TAR) {
		logMO("other_tar", fmt.Sprintf("response for TAR %x, expected %x", resp.TAR[:], cmd.TAR))
		return nil
	}

	por := decodePoR(resp, transport)
	mo.PoR = por
	w.logger.Info("received PoR",
		zap.String("campaign_id", event.CampaignID),
		zap.String("card_id", event.CardID),
		zap.String("mt_msg_id", mtID),
		zap.String("transport", transport),
		zap.Int("status", por.StatusCode),
		zap.Bool("authenticated", por.Authenticated),
		zap.String("counter", por.Counter),
		zap.String("last_sw", por.LastSW),
		zap.String("response_data", por.ResponseDataHex),
	)

	if resp.StatusCode == gsm0348.RespActualResponseSMSSubmit || resp.StatusCode == gsm0348.RespMoreTime {
		// The card sends the actual PoR later: status 0B (TS 31.115 4.1,
		// in an SMS-SUBMIT) or 08 (TS 102 225, more time). Keep waiting.
		logMO("interim", "")
		return nil
	}
	logMO("received", "")
	w.stage.Count(ctx, stagemetrics.Delivered) // the card answered

	mtStatus := "processed"
	errText := ""
	if !por.OK {
		mtStatus = "failed"
		errText = porErrorText(resp)
	}
	// The PoR is stored before the card's next state: once the card (and so
	// the campaign) shows as finished, its MT shows the PoR.
	answer := messageEvent(event, mtID, pipeline.EventAnswer, mtStatus, errText)
	answer.PoR, answer.MOID = por, moID
	w.storeEvent(ctx, answer)
	return w.applyAnswer(ctx, event, state, campaignCtx, cmd, kvn, por, errText)
}

// applyAnswer does what the card's answer to its step means for the card. por
// is nil if the answer could not be decoded. errText says what is wrong with
// the answer. event.MsgID is the message the card answered, if known, and kvn
// the key set of the step.
func (w *CardWorker) applyAnswer(ctx context.Context, event *pipeline.CardEvent, state *execstate.CardState, campaignCtx *campaignExecutionContext, cmd *execstate.CampaignCommandCache, kvn byte, por *pipeline.PoR, errText string) error {
	if por == nil {
		status := "unknown"
		if campaignCtx.params.CampaignType == "scp81" {
			status = "failed" // a trigger changes nothing on the card
		}
		return w.finish(ctx, event.CampaignID, event.CardID, state, status, state.CurrentStep, state.RetryCount, state.LastMsgID, errText)
	}
	w.broadcastCard(event.CampaignID, event.CardID, map[string]interface{}{"por": por})
	accepted := por.StatusCode == int(gsm0348.RespOK)

	if campaignCtx.params.CampaignType == "scp81" {
		// The trigger's PoR. The card may already be in its session (the
		// connection can overtake the PoR): then the PoR is only recorded.
		if state.Status == "in_session" {
			return nil
		}
		if por.OK {
			return w.awaitSession(ctx, event.CampaignID, event.CardID, state)
		}
	}
	if cmd.Check != "" {
		// A key check: status 00 shows the keys work, whatever the command's
		// status word.
		return w.checkAnswered(ctx, campaignCtx, cmd, event.CampaignID, event.CardID, state, kvn, accepted, errText, por)
	}
	if por.OK && campaignCtx.params.CampaignType == keyRotationType && w.rotation != nil {
		params := campaignCtx.params
		problem, err := w.rotation.Confirm(ctx, event.CardID, byte(params.ToKVN), mustHex(por.ResponseDataHex))
		if err != nil {
			return fmt.Errorf("confirm key rotation: %w", err)
		}
		// The card's keys may have changed: the next command loads them again.
		w.cardKeyCache.Delete(event.CardID)
		if problem != "" {
			// The answer does not say what the card has now: check it.
			return w.toStep(ctx, event.CampaignID, event.CardID, state, state.CurrentStep+1,
				"PUT KEY not confirmed: "+problem+"; checking which keys the card has")
		}
		return w.finishWith(ctx, event.CampaignID, event.CardID, state, "completed", state.CurrentStep, state.RetryCount, state.LastMsgID,
			fmt.Sprintf("new key set %02X active", params.ToKVN), por)
	}
	if por.OK {
		return w.advanceOrComplete(ctx, event.CampaignID, event.CardID, state, campaignCtx.commands, por)
	}
	if !accepted && len(otherAttempts(state, isAwaiting(state.Status), event.MsgID)) > 0 {
		// The card refused this copy (often as a counter it already
		// processed). That says nothing about another one.
		return w.finishWith(ctx, event.CampaignID, event.CardID, state, "unknown", state.CurrentStep, state.RetryCount, state.LastMsgID,
			errText+"; another attempt may have run the command", por)
	}
	return w.finishWith(ctx, event.CampaignID, event.CardID, state, "failed", state.CurrentStep, state.RetryCount, state.LastMsgID, errText, por)
}

// otherAttempts returns the attempts of the step that may have reached the
// card besides the one it answered. answered is that one's message if known:
// an answer by SMS-SUBMIT does not say it, but with one candidate it is clear.
func otherAttempts(state *execstate.CardState, waiting bool, answered string) []string {
	ids := state.MayHaveRun
	if waiting && !slices.Contains(ids, state.LastMsgID) {
		ids = append(slices.Clone(ids), state.LastMsgID)
	}
	if answered == "" && len(ids) == 1 {
		return nil
	}
	return without(ids, answered)
}

func without(ids []string, id string) []string {
	return slices.DeleteFunc(slices.Clone(ids), func(s string) bool { return s == id })
}

// decodePoR turns a parsed response packet into the API's PoR.
func decodePoR(resp *gsm0348.ResponsePacket, transport string) *pipeline.PoR {
	por := &pipeline.PoR{
		StatusCode:    int(resp.StatusCode),
		StatusText:    porStatusDescription(resp.StatusCode),
		Authenticated: resp.Authenticated,
		TAR:           hex.EncodeToString(resp.TAR[:]),
		Counter:       hex.EncodeToString(resp.Counter[:]),
		Transport:     transport,
	}
	data := resp.Data
	if resp.Remote != nil {
		n := resp.Remote.Executed
		por.CommandsExecuted = &n
		por.LastSW = fmt.Sprintf("%04x", resp.Remote.LastSW)
		data = resp.Remote.LastData
	}
	por.ResponseDataHex = hex.EncodeToString(data)
	por.OK = resp.StatusCode == gsm0348.RespOK && (resp.Remote == nil || resp.Remote.Success())
	return por
}

func porErrorText(resp *gsm0348.ResponsePacket) string {
	if resp.StatusCode == gsm0348.RespOK && resp.Remote != nil {
		return fmt.Sprintf("the card ran %d command(s); the last ended with status word %04X", resp.Remote.Executed, resp.Remote.LastSW)
	}
	return fmt.Sprintf("the card refused the command: status %02X (%s)", resp.StatusCode, porStatusDescription(resp.StatusCode))
}

// handleTimeout fails or resends a card that waited too long for a report or
// a PoR (event.MsgID is the MT it waited on).
func (w *CardWorker) handleTimeout(ctx context.Context, event *pipeline.CardEvent) error {
	state, err := w.coord.GetCardState(ctx, event.CampaignID, event.CardID)
	if err != nil {
		return fmt.Errorf("get card state: %w", err)
	}
	if state == nil || state.LastMsgID != event.MsgID || state.Status != event.Awaiting || !isAwaiting(state.Status) {
		return nil
	}
	if status, err := w.coord.GetCampaignStatus(ctx, event.CampaignID); err == nil && status == "aborted" {
		return nil
	}
	secs := int(w.responseTimeout / time.Second)
	errText := fmt.Sprintf("no delivery report within %d s", secs)
	switch state.Status {
	case "awaiting_dlr":
		w.stage.Count(ctx, stagemetrics.Failed)
	case "awaiting_por":
		errText = fmt.Sprintf("no proof of receipt from the card within %d s", secs)
		w.stage.Count(ctx, stagemetrics.NoPoR)
	case "awaiting_session":
		errText = fmt.Sprintf("the card did not open an admin session within %d s", secs)
	case "in_session":
		errText = fmt.Sprintf("the admin session did not finish within %d s", secs)
	}
	w.logEvent(ctx, messageEvent(event, event.MsgID, pipeline.EventTimeout, "timeout", errText))
	w.telemetry.recordRetry(ctx, "timeout")
	return w.retryOrFail(ctx, event.CampaignID, event.CardID, errText, true, sentOrLost)
}

// held says that the SMSC did not take an SMS for a reason that has nothing to
// do with the card.
type held int

const (
	sentOrLost    held = iota // the attempt counts
	refusedForNow             // back-pressure
	noLink                    // there is no link to the SMSC
)

// retryOrFail resends the card's current step if attempts are left, otherwise
// ends the card: failed, or unknown if the command may have run on the card.
// mayHaveRun says so for the attempt that just ended; then the command is sent
// again only if the card checks the counter and so refuses a second copy.
// A card whose SMS the SMSC refuses for now waits and tries again without using
// up an attempt, until refusedFor is over. No stage outcome was counted for the
// SMS, so ending the card counts it as failed. Without a link the card waits as
// long as it takes.
func (w *CardWorker) retryOrFail(ctx context.Context, campaignID, cardID, errText string, mayHaveRun bool, why held) error {
	state, err := w.coord.GetCardState(ctx, campaignID, cardID)
	if err != nil {
		return fmt.Errorf("get card state: %w", err)
	}
	if state == nil || isFinal(state.Status) {
		return nil
	}
	campaignCtx, err := w.loadCampaignContext(ctx, campaignID)
	if err != nil {
		return fmt.Errorf("load campaign context: %w", err)
	}
	// The card waits for a new trigger, so it gives back its place: another
	// card can be sent one, also while the campaign is paused.
	if campaignCtx.params.CampaignType == "scp81" && w.scp81 != nil {
		w.scp81.Release(campaignID, cardID)
	}
	if why != sentOrLost {
		wait, ok := linkRecheck, true // then it waits at the link gate
		if why == refusedForNow {
			wait, ok = w.refusedWait(campaignID, cardID, state.CurrentStep)
		}
		if ok {
			next := *state
			next.Status = "pending"
			if err := w.transition(ctx, campaignID, cardID, state, next, fmt.Sprintf("%s; trying again in %s", errText, wait), time.Now(), nil); err != nil {
				return err
			}
			w.queueActivation(ctx, wait, pipeline.CardEvent{
				Type:       "card.activate",
				EventID:    uuid.New().String(),
				CardID:     cardID,
				CampaignID: campaignID,
				Step:       state.CurrentStep,
				RetryCount: state.RetryCount,
				Timestamp:  time.Now(),
			})
			return nil
		}
	}
	w.refusals.Delete(cardID)
	// An SCP81 trigger changes nothing on the card.
	if mayHaveRun && campaignCtx.params.CampaignType != "scp81" {
		s := *state
		s.MayHaveRun = append(slices.Clone(state.MayHaveRun), state.LastMsgID)
		state = &s
	}
	again := state.RetryCount+1 < campaignCtx.params.MaxRetries
	if cmd := campaignCtx.commandByStep[state.CurrentStep]; again && len(state.MayHaveRun) > 0 && !checksCounter(cmd) {
		again = false
		errText += "; not sent again, because the card does not check the counter and could run the command twice"
	}
	if again {
		next := *state
		next.Status = "pending"
		next.RetryCount = state.RetryCount + 1
		if err := w.transition(ctx, campaignID, cardID, state, next, errText+"; sending again", time.Now(), nil); err != nil {
			return err
		}
		w.logger.Info("resending to card",
			zap.String("campaign_id", campaignID),
			zap.String("card_id", cardID),
			zap.Int("attempt", next.RetryCount+1),
			zap.String("reason", errText),
		)
		w.queueActivation(ctx, 0, pipeline.CardEvent{
			Type:       "card.activate",
			EventID:    uuid.New().String(),
			CardID:     cardID,
			CampaignID: campaignID,
			Step:       state.CurrentStep,
			RetryCount: next.RetryCount,
			Timestamp:  time.Now(),
		})
		return nil
	}
	if why == refusedForNow {
		// the last SMS was refused with back-pressure and is not sent again
		w.stage.Count(ctx, stagemetrics.Failed)
	}
	// finish turns failed into unknown for a command that may have run.
	return w.finish(ctx, campaignID, cardID, state, "failed", state.CurrentStep, state.RetryCount, state.LastMsgID, errText)
}

// refusedWait returns how long a card waits after the SMSC refused its SMS for
// now: 1 second, twice as long each time, at most maxRefusedWait. It is false when
// the SMSC has refused this attempt for refusedFor.
func (w *CardWorker) refusedWait(campaignID, cardID string, step int) (time.Duration, bool) {
	r, ok := w.refusals.Load(cardID)
	if !ok || r.campaignID != campaignID || r.step != step {
		r = refusal{campaignID: campaignID, step: step, since: time.Now()}
	}
	if time.Since(r.since) >= w.refusedFor {
		return 0, false
	}
	r.wait = min(max(2*r.wait, time.Second), maxRefusedWait)
	w.refusals.Store(cardID, r)
	return r.wait, true
}

// advanceOrComplete activates the card's next step or completes the card.
func (w *CardWorker) advanceOrComplete(ctx context.Context, campaignID, cardID string, state *execstate.CardState, commands []execstate.CampaignCommandCache, por *pipeline.PoR) error {
	nextStep := -1
	for _, cmd := range commands {
		if cmd.Sequence > state.CurrentStep && (nextStep == -1 || cmd.Sequence < nextStep) {
			nextStep = cmd.Sequence
		}
	}
	if nextStep == -1 {
		return w.finishWith(ctx, campaignID, cardID, state, "completed", state.CurrentStep, state.RetryCount, state.LastMsgID, "", por)
	}
	return w.toStep(ctx, campaignID, cardID, state, nextStep, "")
}

// toStep moves the card to step and activates it; note goes with the state.
func (w *CardWorker) toStep(ctx context.Context, campaignID, cardID string, state *execstate.CardState, step int, note string) error {
	next := execstate.CardState{Status: "pending", CurrentStep: step}
	if state != nil {
		next = *state
		next.Status, next.CurrentStep = "pending", step
	}
	next.RetryCount = 0
	next.Counter, next.MayHaveRun = 0, nil
	if err := w.transition(ctx, campaignID, cardID, state, next, note, time.Now(), nil); err != nil {
		return err
	}
	w.queueActivation(ctx, 0, pipeline.CardEvent{
		Type:       "card.activate",
		EventID:    uuid.New().String(),
		CardID:     cardID,
		CampaignID: campaignID,
		Step:       step,
		Timestamp:  time.Now(),
	})
	return nil
}

// queueActivation queues an activation the engine raises itself (a resend,
// the next step, a queued card's turn). For a throttled campaign it is due at
// the campaign's next free slot: the card waits, it is never failed for the
// throttle. wait comes before the slot, so that cards that wait equally long
// still come one after the other.
func (w *CardWorker) queueActivation(ctx context.Context, wait time.Duration, ev pipeline.CardEvent) {
	// The throttle knows a changed rate; the cached one only stands in until
	// the engine has read it.
	fallback := 0
	if cc, err := w.loadCampaignContext(ctx, ev.CampaignID); err != nil {
		w.logger.Warn("campaign throttle unknown, using the last rate read",
			zap.String("campaign_id", ev.CampaignID), zap.Error(err))
	} else if perSec := cc.params.ThrottleSMSPerSec; perSec != nil {
		fallback = *perSec
	}
	w.events.Push(ev, time.Now().Add(wait+w.throttle.Reserve(ev.CampaignID, ev.Step, fallback)))
}

// finish puts the card in a final state for the campaign, releases the card
// and starts the next campaign waiting for it.
func (w *CardWorker) finish(ctx context.Context, campaignID, cardID string, prev *execstate.CardState, status string, step, retryCount int, lastMsgID, errText string) error {
	return w.finishWith(ctx, campaignID, cardID, prev, status, step, retryCount, lastMsgID, errText, nil)
}

// finishWith is finish with the PoR that decided the final state. Without one,
// a command that may have run on the card ends as unknown, not failed.
func (w *CardWorker) finishWith(ctx context.Context, campaignID, cardID string, prev *execstate.CardState, status string, step, retryCount int, lastMsgID, errText string, por *pipeline.PoR) error {
	if status == "failed" && por == nil && prev != nil && len(prev.MayHaveRun) > 0 {
		status = "unknown"
	}
	if status == "failed" || status == "unknown" {
		if handled, err := w.checkInstead(ctx, campaignID, cardID, prev, status, step, errText); handled || err != nil {
			return err
		}
	}
	return w.end(ctx, campaignID, cardID, prev, status, step, retryCount, lastMsgID, errText, por)
}

// end puts the card in its final state (finishWith without the key checks).
func (w *CardWorker) end(ctx context.Context, campaignID, cardID string, prev *execstate.CardState, status string, step, retryCount int, lastMsgID, errText string, por *pipeline.PoR) error {
	if err := w.transition(ctx, campaignID, cardID, prev, execstate.CardState{
		CurrentStep: step,
		Status:      status,
		RetryCount:  retryCount,
		LastMsgID:   lastMsgID,
	}, errText, time.Now(), por); err != nil {
		return err
	}
	data := map[string]interface{}{"status": status}
	if errText != "" {
		data["last_error"] = errText
	}
	w.broadcastCard(campaignID, cardID, data)
	if status == "completed" {
		w.logger.Info("card completed", zap.String("campaign_id", campaignID), zap.String("card_id", cardID))
	} else {
		w.logger.Warn("card "+status, zap.String("campaign_id", campaignID), zap.String("card_id", cardID), zap.String("reason", errText))
	}
	w.telemetry.recordCardProcessed(ctx, status)
	w.cardKeyCache.Delete(cardID)
	w.refusals.Delete(cardID)
	w.counterStore.EvictCard(cardID)
	if w.scp81 != nil {
		w.scp81.Release(campaignID, cardID)
	}
	w.releaseCard(ctx, campaignID, cardID)
	return nil
}

// releaseCard drops the campaign's lease on the card and activates the
// campaign that has waited longest for it.
func (w *CardWorker) releaseCard(ctx context.Context, campaignID, cardID string) {
	if w.leases == nil {
		return
	}
	if err := w.leases.Release(ctx, cardID, campaignID); err != nil {
		w.logger.Warn("release card lease", zap.String("card_id", cardID), zap.Error(err))
		return
	}
	next, err := w.leases.NextQueued(ctx, cardID)
	if err != nil {
		w.logger.Warn("next queued campaign", zap.String("card_id", cardID), zap.Error(err))
		return
	}
	if next != nil {
		w.wake(ctx, *next)
	}
}

func (w *CardWorker) wake(ctx context.Context, q QueuedCard) {
	w.queueActivation(ctx, 0, pipeline.CardEvent{
		Type:       "card.activate",
		EventID:    uuid.New().String(),
		CardID:     q.CardID,
		CampaignID: q.CampaignID,
		Step:       q.Step,
		RetryCount: q.RetryCount,
		Timestamp:  time.Now(),
	})
}

// transition records the card's next state: in the process cache at once and
// in card_states through the batched writer.
func (w *CardWorker) transition(ctx context.Context, campaignID, cardID string, prev *execstate.CardState, next execstate.CardState, errText string, ts time.Time, por *pipeline.PoR) error {
	next = sequenced(campaignID, prev, next)
	if err := w.coord.SetCardState(ctx, campaignID, cardID, &next); err != nil {
		w.logger.Warn("set card state", zap.Error(err))
	}
	if w.cardState == nil {
		return nil
	}
	change := stateChange(campaignID, cardID, prev, next, errText, ts, por)
	if isFinal(next.Status) {
		// Until it is stored, the memory is the only one that knows it.
		change.Stored = func() { w.coord.EvictCardState(campaignID, cardID) }
	}
	if err := w.cardState.WriteCardState(ctx, change); err != nil {
		return fmt.Errorf("write card state: %w", err)
	}
	return nil
}

// recordSend stores the state a card is sent in (awaiting_dlr with the step's
// counter and the message id) and returns once it is committed; only then may
// the SMS leave. If the engine stops right after, the restarted engine finds
// the card waiting with this counter: it resends the same packet, which a card
// that already ran the command refuses, or ends the card unknown. Without the
// commit the database could still show the card pending without a counter,
// and the restarted engine would send the command again with a new counter,
// which the card would run a second time.
func (w *CardWorker) recordSend(ctx context.Context, campaignID, cardID string, prev *execstate.CardState, next execstate.CardState, ts time.Time) error {
	next = sequenced(campaignID, prev, next)
	if w.cardState != nil {
		if err := w.cardState.WriteCardStateDurable(ctx, stateChange(campaignID, cardID, prev, next, "", ts, nil)); err != nil {
			return fmt.Errorf("store the send: %w", err)
		}
	}
	if err := w.coord.SetCardState(ctx, campaignID, cardID, &next); err != nil {
		w.logger.Warn("set card state", zap.Error(err))
	}
	return nil
}

// sequenced gives next the campaign and the transition number after prev.
func sequenced(campaignID string, prev *execstate.CardState, next execstate.CardState) execstate.CardState {
	next.CampaignID = campaignID
	next.TransitionSeq = 1
	if prev != nil {
		next.TransitionSeq = prev.TransitionSeq + 1
	}
	return next
}

func stateChange(campaignID, cardID string, prev *execstate.CardState, st execstate.CardState, errText string, ts time.Time, por *pipeline.PoR) pipeline.CardStateChange {
	was := ""
	if prev != nil {
		was = prev.Status
	}
	return pipeline.CardStateChange{
		Was:           was,
		CampaignID:    campaignID,
		CardID:        cardID,
		Status:        st.Status,
		CurrentStep:   st.CurrentStep,
		RetryCount:    st.RetryCount,
		LastMsgID:     st.LastMsgID,
		LastError:     errText,
		Timestamp:     ts,
		TransitionSeq: st.TransitionSeq,
		Counter:       st.Counter,
		MayHaveRun:    st.MayHaveRun,
		PoR:           por,
	}
}

// messageEvent is an event of the message msgID, happening now. status and
// errText are left out when empty, except that the card's answer clears the
// error of an earlier event.
func messageEvent(e *pipeline.CardEvent, msgID string, kind int16, status, errText string) pipeline.MessageEvent {
	ev := pipeline.MessageEvent{MessageID: msgID, CardID: e.CardID, CampaignID: e.CampaignID, Event: kind,
		At: time.Now().UTC(), Status: status}
	if errText != "" || kind == pipeline.EventAnswer {
		ev.Error = &errText
	}
	return ev
}

// logEvent queues an event for the message log.
func (w *CardWorker) logEvent(ctx context.Context, ev pipeline.MessageEvent) {
	if ev.MessageID == "" {
		return
	}
	if err := w.logProducer.Publish(ctx, ev); err != nil {
		w.logger.Warn("message event not logged", zap.Error(err))
	}
}

// storeEventWait bounds how long storeEvent waits for the commit.
const storeEventWait = 10 * time.Second

// storeEvent is logEvent returning once the event is committed, for an event
// that must be visible before the card state that follows it. The card goes on
// if the commit does not come in time.
func (w *CardWorker) storeEvent(ctx context.Context, ev pipeline.MessageEvent) {
	if ev.MessageID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, storeEventWait)
	defer cancel()
	if err := w.logProducer.PublishDurable(ctx, ev); err != nil {
		w.logger.Warn("message event not stored before the card state", zap.String("card_id", ev.CardID),
			zap.String("msg_id", ev.MessageID), zap.Error(err))
	}
}

func (w *CardWorker) broadcastCard(campaignID, cardID string, data map[string]interface{}) {
	if w.wsHub == nil {
		return
	}
	w.wsHub.BroadcastToCampaign(campaignID, &WSEvent{Type: "card_status", CampaignID: campaignID, CardID: cardID, Data: data})
}

func isFinal(status string) bool { return execstate.IsFinalStatus(status) }

// checksCounter reports whether the card refuses a counter value it has
// already processed (TS 102 225 5.1.1, b4 and b5 of the first SPI octet).
func checksCounter(cmd *execstate.CampaignCommandCache) bool {
	if cmd == nil {
		return false
	}
	m := parseCounterMode(cmd.CounterMode)
	return m == gsm0348.CounterReplayCheck || m == gsm0348.CounterStrict
}

// counterKnown reports whether the answer says which command it belongs to.
// Its counter is a copy of the command's, but zero without counters or when
// the card cannot authenticate the sender (TS 102 225 4.1 and 5.2), and after
// a key or header error the card may not have read it at all.
func counterKnown(resp *gsm0348.ResponsePacket) bool {
	switch resp.StatusCode {
	case gsm0348.RespRCCCDSFailed, gsm0348.RespCipheringError, gsm0348.RespUnidentifiedSecurityError:
		return false
	}
	return resp.Counter != [5]byte{}
}

// counterBytes is the CNTR field for a counter value.
func counterBytes(v int64) []byte {
	var b [8]byte
	binary.BigEndian.PutUint64(b[:], uint64(v))
	return b[3:]
}

func isAwaiting(status string) bool {
	return status == "awaiting_dlr" || status == "awaiting_por" || isSessionState(status)
}

// isSessionState: SCP81 trigger delivered (awaiting_session) or admin
// session running (in_session).
func isSessionState(status string) bool {
	return status == "awaiting_session" || status == "in_session"
}

// RunSweeper periodically (1) sends a timeout event for cards that waited
// longer than the response timeout for a report or a PoR and (2) activates
// queued cards whose card has become free, in case a wake-up was missed.
func (w *CardWorker) RunSweeper(ctx context.Context, interval time.Duration) {
	if w.leases == nil {
		return
	}
	t := time.NewTicker(interval)
	defer t.Stop()
	// A card is overdue (or ready) until its event is handled, so a sweep can
	// list it again: the same event is queued once per sweepRepeat.
	queued := map[string]time.Time{}
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		now := time.Now()
		for k, at := range queued {
			if now.Sub(at) > sweepRepeat {
				delete(queued, k)
			}
		}
		for _, card := range w.leases.CardsWithStored() {
			w.events.Push(pipeline.CardEvent{Type: "card.stored", EventID: uuid.New().String(), CardID: card, Timestamp: now}, now)
		}
		once := func(key string) bool {
			if _, ok := queued[key]; ok {
				return false
			}
			queued[key] = now
			return true
		}
		overdue, err := w.leases.Overdue(ctx, w.responseTimeout)
		if err != nil {
			w.logger.Warn("sweeper: overdue cards", zap.Error(err))
		} else if w.receipts != nil {
			var noReceipt []OverdueCard
			overdue = slices.DeleteFunc(overdue, func(o OverdueCard) bool {
				if o.Status != "awaiting_dlr" {
					return false
				}
				noReceipt = append(noReceipt, o)
				return true
			})
			w.receipts.look(ctx, noReceipt, now)
		}
		for _, o := range overdue {
			if !once("timeout/" + o.CampaignID + "/" + o.CardID + "/" + o.MsgID) {
				continue
			}
			w.timeUp(o)
		}
		ready, err := w.leases.ReadyQueued(ctx)
		if err != nil {
			w.logger.Warn("sweeper: queued cards", zap.Error(err))
		}
		for _, q := range ready {
			if once(fmt.Sprintf("wake/%s/%s/%d/%d", q.CampaignID, q.CardID, q.Step, q.RetryCount)) {
				w.wake(ctx, q)
			}
		}
	}
}

// timeUp queues the end of a card's wait.
func (w *CardWorker) timeUp(o OverdueCard) {
	now := time.Now()
	w.events.Push(pipeline.CardEvent{
		Type:       "card.response_timeout",
		EventID:    uuid.New().String(),
		CardID:     o.CardID,
		CampaignID: o.CampaignID,
		MsgID:      o.MsgID,
		Awaiting:   o.Status,
		Timestamp:  now,
	}, now)
}

// sweepRepeat is how long the sweeper waits before it queues the same timeout
// or wake-up again.
const sweepRepeat = time.Minute

// loadProfileCached loads a card profile using cache-aside: try the coordination store first, fall back to DB.
func (w *CardWorker) loadProfileCached(ctx context.Context, profileID string) (*db.Profile, error) {
	var profile db.Profile
	err := w.coord.GetCachedProfile(ctx, profileID, &profile)
	if err != nil && !errors.Is(err, execstate.ErrCacheMiss) {
		w.logger.Warn("profile cache error", zap.Error(err))
	}
	if err == nil {
		return &profile, nil
	}
	// Cache miss or error — load from DB.
	if err := w.db.WithContext(ctx).First(&profile, "id = ?", profileID).Error; err != nil {
		return nil, fmt.Errorf("load profile %s: %w", profileID, err)
	}
	_ = w.coord.CacheProfile(ctx, profileID, &profile)
	return &profile, nil
}

// loadCampaignParamsCached loads campaign params using cache-aside: try the coordination store first, fall back to DB.
func (w *CardWorker) loadCampaignParamsCached(ctx context.Context, campaignID string) (*execstate.CampaignParams, error) {
	params, err := w.coord.GetCachedCampaignParams(ctx, campaignID)
	if err != nil {
		w.logger.Warn("campaign params cache error", zap.Error(err))
	}
	if params != nil {
		return params, nil
	}
	// Cache miss — load from DB.
	var campaign db.Campaign
	if err := w.db.WithContext(ctx).Select("max_concat_override", "throttle_sms_per_sec", "max_attempts", "campaign_type", "template_params").
		First(&campaign, "id = ?", campaignID).Error; err != nil {
		return nil, fmt.Errorf("load campaign params from db: %w", err)
	}
	params = &execstate.CampaignParams{
		MaxConcatOverride: campaign.MaxConcatOverride,
		ThrottleSMSPerSec: campaign.ThrottleSMSPerSec,
		MaxRetries:        campaign.MaxAttempts,
		CampaignType:      campaign.CampaignType,
	}
	if campaign.CampaignType == keyRotationType {
		var kv struct {
			ToKVN int `json:"to_kvn"`
		}
		if err := json.Unmarshal(campaign.TemplateParams, &kv); err != nil {
			return nil, fmt.Errorf("key rotation parameters: %w", err)
		}
		params.ToKVN = kv.ToKVN
	}
	_ = w.coord.CacheCampaignParams(ctx, campaignID, params)
	return params, nil
}

// loadCampaignCommands loads campaign commands from the coordination store, falling back to DB.
func (w *CardWorker) loadCampaignCommands(ctx context.Context, campaignID string) ([]execstate.CampaignCommandCache, error) {
	commands, err := w.coord.GetCampaignCommands(ctx, campaignID)
	if err != nil {
		w.logger.Warn("campaign commands cache error", zap.String("campaign_id", campaignID), zap.Error(err))
	}
	if commands != nil {
		return commands, nil
	}

	// Cache miss — load from DB.
	var dbCmds []db.CampaignCommand
	if err := w.db.WithContext(ctx).
		Preload("Application").
		Where("campaign_id = ?", campaignID).
		Order("sequence ASC").
		Find(&dbCmds).Error; err != nil {
		return nil, fmt.Errorf("load campaign commands from db: %w", err)
	}

	commands = make([]execstate.CampaignCommandCache, len(dbCmds))
	for i, dc := range dbCmds {
		commands[i] = execstate.CampaignCommandCache{
			Sequence:       dc.Sequence,
			ApplicationID:  dc.ApplicationID.String(),
			Script:         dc.Script,
			ExpectResponse: dc.ExpectResponse,
			TAR:            dc.Application.TAR,
			KIcAlgo:        dc.Application.KIcAlgo,
			KIcMode:        dc.Application.KIcMode,
			KIdAlgo:        dc.Application.KIdAlgo,
			KIdMode:        dc.Application.KIdMode,
			CertMode:       dc.Application.CertificationMode,
			Ciphered:       dc.Application.Ciphered,
			CounterMode:    dc.Application.CounterMode,
			PORMode:        dc.Application.PORMode,
			PORProtocol:    dc.Application.PORProtocol,
			PORCiphered:    dc.Application.PORCiphered,
			PORCertMode:    dc.Application.PORCertMode,
		}
	}

	// Cache for the next cards.
	_ = w.coord.CacheCampaignCommands(ctx, campaignID, commands)

	return commands, nil
}

func (w *CardWorker) loadCardKeys(ctx context.Context, cardID string) (*keystore.CardKeyMaterial, error) {
	if cached, ok := w.cardKeyCache.Load(cardID); ok {
		return cached, nil
	}
	keys, err := w.keyStore.GetKeys(ctx, cardID)
	if err != nil {
		return nil, err
	}
	w.cardKeyCache.Store(cardID, keys)
	return keys, nil
}

// PreloadCardKeys populates the process-local card key cache from a
// batch-loaded map. Called by the planner's BatchPreloader before shard
// events are published, eliminating per-card Postgres reads during execution.
func (w *CardWorker) PreloadCardKeys(keys map[string]*keystore.CardKeyMaterial) {
	for cardID, km := range keys {
		w.cardKeyCache.Store(cardID, km)
	}
}

func (w *CardWorker) loadCampaignContext(ctx context.Context, campaignID string) (*campaignExecutionContext, error) {
	// Fast path: check process-local cache (no allocations, no network).
	if cached, ok := w.campaignCache.Load(campaignID); ok {
		cec := cached.(*campaignExecutionContext)
		if time.Since(cec.cachedAt) < campaignCacheTTL {
			if w.cacheHits != nil {
				w.cacheHits.Add(ctx, 1)
			}
			return cec, nil
		}
		// TTL expired — evict and reload.
		w.campaignCache.Delete(campaignID)
	}

	// Cache miss — use singleflight to coalesce concurrent misses for the
	// same campaign (e.g. when many cards activate simultaneously).
	if w.cacheMisses != nil {
		w.cacheMisses.Add(ctx, 1)
	}
	result, err, _ := w.campaignSF.Do(campaignID, func() (interface{}, error) {
		// Double-check: another goroutine in the same singleflight group
		// may have already populated the cache.
		if cached, ok := w.campaignCache.Load(campaignID); ok {
			cec := cached.(*campaignExecutionContext)
			if time.Since(cec.cachedAt) < campaignCacheTTL {
				return cec, nil
			}
			w.campaignCache.Delete(campaignID)
		}

		commands, err := w.loadCampaignCommands(ctx, campaignID)
		if err != nil {
			return nil, err
		}
		params, err := w.loadCampaignParamsCached(ctx, campaignID)
		if err != nil {
			return nil, err
		}

		commands = withCheckSteps(commands, params.CampaignType)
		commandByStep := make(map[int]*execstate.CampaignCommandCache, len(commands))
		for i := range commands {
			commandByStep[commands[i].Sequence] = &commands[i]
			// so that cards that queue for a step before its first command is
			// built take enough slots
			w.throttle.ExpectParts(campaignID, commands[i].Sequence, leastParts(len(commands[i].Script)))
		}

		cec := &campaignExecutionContext{
			commands:      commands,
			commandByStep: commandByStep,
			params:        params,
			cachedAt:      time.Now(),
		}
		w.campaignCache.Store(campaignID, cec)
		return cec, nil
	})
	if err != nil {
		return nil, err
	}
	return result.(*campaignExecutionContext), nil
}

// leastParts estimates the SMS of a script of n bytes: with no checksum and no
// padding, in SMS of 140 bytes.
func leastParts(n int) int {
	parts, err := smsframe.SplitForConcat(make([]byte, 16+n), 140, 255)
	if err != nil {
		return 1 // too long to be sent at all
	}
	return len(parts)
}

// InvalidateCampaignCache removes a campaign's cached context.
func (w *CardWorker) InvalidateCampaignCache(campaignID string) {
	w.campaignCache.Delete(campaignID)
}

// ForgetCards drops what is remembered of the cards that gone names: another
// engine works on them now and can change their keys.
func (w *CardWorker) ForgetCards(gone func(cardID string) bool) {
	w.cardKeyCache.DeleteFunc(gone)
	w.refusals.DeleteFunc(gone)
}

// StartCacheSweeper runs a background goroutine that periodically evicts
// expired campaign context entries. Call once at startup; stops when ctx
// is cancelled.
func (w *CardWorker) StartCacheSweeper(ctx context.Context) {
	go func() {
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				now := time.Now()
				w.campaignCache.Range(func(key, value any) bool {
					cec := value.(*campaignExecutionContext)
					if now.Sub(cec.cachedAt) >= campaignCacheTTL {
						w.campaignCache.Delete(key)
					}
					return true
				})
			}
		}
	}()
}

// SecurityProfileOf is the packet builder's profile of an application's
// settings (key set 1); the API validates applications on save with it.
func SecurityProfileOf(cmd *execstate.CampaignCommandCache) *gsm0348.SecurityProfile {
	return buildSecProfile(cmd, 1)
}

// buildSecProfile converts a CampaignCommandCache to a gsm0348.SecurityProfile
// over the card's key set kvn.
func buildSecProfile(cmd *execstate.CampaignCommandCache, kvn byte) *gsm0348.SecurityProfile {
	return &gsm0348.SecurityProfile{
		CertMode:    parseCertificationMode(cmd.CertMode),
		Ciphered:    cmd.Ciphered,
		CounterMode: parseCounterMode(cmd.CounterMode),
		PoRMode:     parsePoRMode(cmd.PORMode),
		PoRCertMode: parseCertificationMode(cmd.PORCertMode),
		PoRCiphered: cmd.PORCiphered,
		PoRProtocol: parsePoRProtocol(cmd.PORProtocol),

		KIcAlgo:     parseAlgo(cmd.KIcAlgo),
		KIcMode:     parseCipherMode(cmd.KIcMode),
		KIcKeysetID: kvn,

		KIDAlgo:     parseAlgo(cmd.KIdAlgo),
		KIDMode:     parseCipherMode(cmd.KIdMode),
		KIDKeysetID: kvn,
	}
}

// awaitSession moves a card whose SCP81 trigger was taken (PoR OK, or
// delivered when no PoR is asked) to awaiting_session: the card now opens
// its TLS connection to the admin server.
func (w *CardWorker) awaitSession(ctx context.Context, campaignID, cardID string, state *execstate.CardState) error {
	if state.Status == "awaiting_session" || state.Status == "in_session" {
		return nil
	}
	next := *state
	next.Status = "awaiting_session"
	if err := w.transition(ctx, campaignID, cardID, state, next, "", time.Now(), nil); err != nil {
		return err
	}
	w.broadcastCard(campaignID, cardID, map[string]interface{}{"status": "awaiting_session"})
	return nil
}

// handleSessionStarted: the card connected for the trigger event.MsgID. The
// connection may come before the report or the PoR.
func (w *CardWorker) handleSessionStarted(ctx context.Context, event *pipeline.CardEvent) error {
	state, err := w.coord.GetCardState(ctx, event.CampaignID, event.CardID)
	if err != nil {
		return fmt.Errorf("get card state: %w", err)
	}
	if state == nil || state.LastMsgID != event.MsgID || !isAwaiting(state.Status) || state.Status == "in_session" {
		return nil
	}
	next := *state
	next.Status = "in_session"
	if err := w.transition(ctx, event.CampaignID, event.CardID, state, next, "", time.Now(), nil); err != nil {
		return err
	}
	w.broadcastCard(event.CampaignID, event.CardID, map[string]interface{}{"status": "in_session", "session_id": event.SessionID})
	return nil
}

// handleSessionFinished: the admin session for trigger event.MsgID ended.
// Success completes the card (an SCP81 campaign has one trigger step);
// a retryable failure sends a new trigger if attempts are left.
func (w *CardWorker) handleSessionFinished(ctx context.Context, event *pipeline.CardEvent) error {
	state, err := w.coord.GetCardState(ctx, event.CampaignID, event.CardID)
	if err != nil {
		return fmt.Errorf("get card state: %w", err)
	}
	if state == nil || state.LastMsgID != event.MsgID || !isAwaiting(state.Status) {
		return nil
	}
	if event.SessionOK {
		campaignCtx, err := w.loadCampaignContext(ctx, event.CampaignID)
		if err != nil {
			return fmt.Errorf("load campaign context: %w", err)
		}
		return w.advanceOrComplete(ctx, event.CampaignID, event.CardID, state, campaignCtx.commands, nil)
	}
	errText := event.Detail
	if errText == "" {
		errText = "the admin session failed"
	}
	if event.Retryable {
		w.telemetry.recordRetry(ctx, "scp81_session")
		return w.retryOrFail(ctx, event.CampaignID, event.CardID, errText, false, sentOrLost)
	}
	return w.finish(ctx, event.CampaignID, event.CardID, state, "failed", state.CurrentStep, state.RetryCount, state.LastMsgID, errText)
}
