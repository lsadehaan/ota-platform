package transport

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.uber.org/zap"

	"github.com/idnteq/go-smsc/smpp"
	"ota-platform/internal/cluster"
	"ota-platform/internal/execstate"
	"ota-platform/internal/pipeline"
	"ota-platform/internal/stagemetrics"
)

// correlationTTL: an SMS can wait in the SMSC for days until the phone is back.
const correlationTTL = execstate.MessageLife

// TagDeliverReport is the vendor TLV in which the lab's SS7 gateway returns
// the handset's SMS-DELIVER-REPORT TPDU in a delivery receipt.
const TagDeliverReport smpp.Tag = 0x1400

// TagServingNode is the vendor TLV in which an SMSC returns the global title
// of the serving MSC/VLR (from SRI-for-SM) in a delivery receipt: E.164
// digits as ASCII. See docs/campaign-globe.md.
const TagServingNode smpp.Tag = 0x1402

// How long a receipt waits for its submit's correlation (the receipt can
// overtake the submit_sm_resp handling on another goroutine, or arrive after
// a restart, when only the message log knows the message).
const correlationWait = 3 * time.Second

// passOnWait is how long a receipt or answer is held while the card has no
// engine that can take it. Then the SMSC gets an error and sends it again: held
// longer, the messages for the cards of a dead engine would leave no room for
// the others.
const passOnWait = 2 * time.Second

type correlationEntry struct {
	mapping   *execstate.SMPPMapping
	expiresAt time.Time
}

// InProcessGateway submits the engine's SMS over SMPP and turns receipts and
// MO messages into card events.
//
// Receipts are matched to the MT by the SMSC message id: first in process
// memory, then in the message log (the id is stored at submit). An MO is
// matched to the card by its source address and to the campaign that
// currently holds the card's lease.
//
// The SMSC sends receipts and answers on any of its links, so also to an
// engine that does not own the card. It passes them on, and acknowledges them
// once the owner has them.
type InProcessGateway struct {
	smppPool     SMPPClient
	patience     time.Duration // how long an SMS waits for a place in the window
	bus          *pipeline.Bus
	correlations sync.Map // smppMsgID -> *correlationEntry
	multipart    sync.Map // msgID -> *multipartState
	sent         sync.Map // msgID -> *sentParts
	outbox       *pipeline.Outbox
	throttle     *pipeline.Throttle // nil: no cap
	gate         *pipeline.SendGate // nil: always open
	resolver     MSISDNResolver
	coordination CoordinationStore
	owners       Owners
	logger       *zap.Logger
	telemetry    *gatewayTelemetry
	stage        *stagemetrics.Recorder
	window       int // SMPP window size times connections
	link         LinkConfig
	closed       chan struct{} // the links are closed for good
}

// LinkConfig is the SMPP bind as configured (no password).
type LinkConfig struct {
	Host        string `json:"host"`
	Port        int    `json:"port"`
	SystemID    string `json:"system_id"`
	SourceAddr  string `json:"source_addr"`
	Connections int    `json:"connections"`
	WindowSize  int    `json:"window_size"`
	TLS         bool   `json:"tls"`
}

// Link is the configured bind.
func (g *InProcessGateway) Link() LinkConfig { return g.link }

// ActiveConnections is the number of bound SMPP connections.
func (g *InProcessGateway) ActiveConnections() int { return g.smppPool.ActiveConnections() }

// multipartState collects the receipts of one message's parts.
type multipartState struct {
	cardID   string
	mu       sync.Mutex
	total    int
	resolved map[int]bool // the parts with a receipt
	status   string       // the worst so far: not delivered, then unknown, then DELIVRD
	errCode  string       // of that part
	reported bool         // the executor has the outcome
}

// add takes in the receipt of one part.
func (s *multipartState) add(part int, status, errCode string) {
	s.resolved[part] = true
	if len(s.resolved) == 1 || rank(status) > rank(s.status) {
		s.status, s.errCode = status, errCode
	}
}

// NewInProcessGateway creates the gateway and its SMPP pool.
func NewInProcessGateway(
	smppConfig smpp.Config,
	poolConfig smpp.PoolConfig,
	bus *pipeline.Bus,
	coordination CoordinationStore,
	owners Owners,
	resolver MSISDNResolver,
	logger *zap.Logger,
) *InProcessGateway {
	g := &InProcessGateway{
		closed:       make(chan struct{}),
		bus:          bus,
		outbox:       bus.Outbox,
		coordination: coordination,
		owners:       owners,
		resolver:     resolver,
		logger:       logger,
		telemetry:    newGatewayTelemetry(logger),
		patience:     poolConfig.SubmitTimeout,
		window:       max(poolConfig.WindowSize, 0) * max(poolConfig.Connections, 0),
		link: LinkConfig{Host: smppConfig.Host, Port: smppConfig.Port, SystemID: smppConfig.SystemID,
			SourceAddr: smppConfig.SourceAddr, Connections: poolConfig.Connections, WindowSize: poolConfig.WindowSize,
			TLS: smppConfig.TLSEnabled},
	}
	if r, err := stagemetrics.New(otel.Meter("ota-engine-stage")); err != nil {
		logger.Warn("create stage metrics", zap.Error(err))
	} else {
		g.stage = r
	}
	poolConfig.SubmitTimeout = poolWait // the rest of the wait is submitWhenFree's
	g.smppPool = smpp.NewPool(smppConfig, poolConfig, g.deliverHandler, logger.Named("smpp-pool"))
	return g
}

// Start connects the SMPP pool and starts background cleanup. If the SMSC
// cannot be reached yet, it keeps trying every few seconds in the background;
// until then the cards wait.
func (g *InProcessGateway) Start(ctx context.Context) error {
	go g.cleanupCorrelations(ctx)
	if err := g.smppPool.Connect(ctx); err != nil {
		g.logger.Warn("SMSC not reachable, retrying every 3 s", zap.Error(err))
		go g.connectLoop(ctx)
		return nil
	}
	g.logger.Info("SMPP pool connected", zap.Int("active", g.smppPool.ActiveConnections()))
	return nil
}

func (g *InProcessGateway) connectLoop(ctx context.Context) {
	t := time.NewTicker(3 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if err := g.smppPool.Connect(ctx); err == nil {
			g.logger.Info("SMPP pool connected", zap.Int("active", g.smppPool.ActiveConnections()))
			return
		}
	}
}

// SetPace makes the SMS wait while the SMSC is full, and keeps them to the
// link's cap as they leave. Call it before the first SMS.
func (g *InProcessGateway) SetPace(gate *pipeline.SendGate, t *pipeline.Throttle) {
	g.gate, g.throttle = gate, t
}

// Load is the SMSC link as the send gate asks it.
func (g *InProcessGateway) Load() pipeline.SMSCLoad { return g.smppPool }

// SetStageMetrics replaces the recorder of the stage outcomes (tests).
func (g *InProcessGateway) SetStageMetrics(r *stagemetrics.Recorder) { g.stage = r }

// WindowCapacity is the SMPP window size times the connections.
func (g *InProcessGateway) WindowCapacity() int64 { return int64(g.window) }

// WindowInUse is the number of SMS parts sent and not answered yet.
func (g *InProcessGateway) WindowInUse() int64 {
	return int64(math.Round(g.smppPool.WindowUtilization() * float64(g.window)))
}

// Close shuts down the SMPP pool.
func (g *InProcessGateway) Close() error {
	g.logger.Info("shutting down in-process gateway")
	err := g.smppPool.Close()
	close(g.closed)
	return err
}

// errStopping: the engine stops, the SMS was not sent.
var errStopping = errors.New("the engine is stopping")

// errNoLink: there is no link to the SMSC, the SMS was not sent.
var errNoLink = errors.New("no link to the SMSC")

// errNoPlace: the link had no place in its window for as long as the submit
// timeout, the SMS was not sent.
var errNoPlace = errors.New("no place in the SMPP window")

// poolWait is how long the pool waits for a place in the window before
// submitWhenFree looks whether there still is a link.
const poolWait = time.Second

// errDropped: the SMS is not wanted any more, it was not sent.
var errDropped = errors.New("the campaign was aborted or another engine has the card")

// Later is asked before HandleSendSMS. If the SMS of the message leave too early
// for the rate of its campaign, which is so after they piled up behind a full
// SMSC, it returns what waits until they may.
func (g *InProcessGateway) Later(msg *pipeline.SendSMSMessage) (wait func()) {
	if g.gate == nil || g.throttle == nil || g.gate.Wait(g.closed) != nil {
		return nil
	}
	w := g.throttle.TakeWire(msg.CampaignID, len(msg.Parts))
	if w == nil {
		return nil
	}
	return func() { w(g.closed) }
}

const (
	wantedFor = 5 * time.Second        // how long it is known that a message is still wanted
	soon      = 100 * time.Millisecond // an SMS that leaves later than this after its turn needs a new one
)

// pass waits until one SMS of the message may leave.
func (g *InProcessGateway) pass(ctx context.Context, msg *pipeline.SendSMSMessage) error {
	var known time.Time
	for {
		if g.gate != nil && g.gate.Wait(g.closed) != nil {
			return errStopping
		}
		if g.throttle != nil && !g.throttle.WaitWire(g.closed) {
			return errStopping
		}
		turn := time.Now()
		if turn.Sub(known) > wantedFor {
			if !g.wanted(ctx, msg) {
				return errDropped
			}
			known = time.Now()
		}
		// The SMSC can have filled up while this SMS waited for its turn.
		if time.Since(turn) < soon && (g.gate == nil || g.gate.Open()) {
			return nil
		}
	}
}

// wanted: an SMS can have waited for a while. Should the card be with another
// engine that has given up on this message, it must not go out after the next one.
func (g *InProcessGateway) wanted(ctx context.Context, msg *pipeline.SendSMSMessage) bool {
	if !g.owners.Mine(msg.CardID) && !g.owners.Wanted(ctx, MessageRef{msg.MsgID, msg.CardID, msg.CampaignID}) {
		return false
	}
	status, err := g.coordination.GetCampaignStatus(ctx, msg.CampaignID)
	return err != nil || status != "aborted"
}

// submitWhenFree sends one SMS when a link has a place in its window.
func (g *InProcessGateway) submitWhenFree(req *smpp.SubmitRequest) (*smpp.SubmitResponse, error) {
	deadline := time.Now().Add(g.patience)
	for {
		if g.smppPool.ActiveConnections() == 0 {
			return nil, errNoLink
		}
		resp, err := g.smppPool.Submit(req)
		var se *smpp.StatusError
		if err == nil || errors.Is(err, smpp.ErrResponseTimeout) || errors.As(err, &se) {
			return resp, err
		}
		// Any other error of the pool means that the SMS did not leave: no
		// link, no place, or the link broke while it was written.
		if !time.Now().Before(deadline) {
			return nil, fmt.Errorf("%w: %w", errNoPlace, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// submit sends one SMS, and does not wait for a place in the window any more
// when the engine stops.
func (g *InProcessGateway) submit(req *smpp.SubmitRequest) (*smpp.SubmitResponse, error) {
	select {
	case <-g.closed:
		return nil, errStopping
	default:
	}
	type result struct {
		resp *smpp.SubmitResponse
		err  error
	}
	done := make(chan result, 1)
	go func() {
		resp, err := g.submitWhenFree(req)
		done <- result{resp, err}
	}()
	select {
	case r := <-done:
		return r.resp, r.err
	case <-g.closed:
	}
	select {
	case r := <-done:
		return r.resp, r.err
	case <-time.After(time.Second):
		return nil, smpp.ErrResponseTimeout // most likely it still waited, but it may have gone
	}
}

// HandleSendSMS submits the parts of one MT and records the SMSC message id.
func (g *InProcessGateway) HandleSendSMS(ctx context.Context, msg pipeline.SendSMSMessage) error {
	ctx, span := g.telemetry.startSpan(ctx, "inprocess-gateway.send-sms",
		attribute.String("ota.msg_id", msg.MsgID),
		attribute.String("ota.campaign_id", msg.CampaignID),
		attribute.String("ota.card_id", msg.CardID),
		attribute.String("ota.msisdn", msg.MSISDN),
		attribute.Int("ota.parts", len(msg.Parts)),
	)
	var handleErr error
	defer func() { g.telemetry.finishSpan(span, handleErr) }()

	defer g.left(msg.MsgID)
	if len(msg.Parts) > 1 {
		if leave, ok := g.owners.Enter(msg.CardID); ok {
			g.multipart.Store(msg.MsgID, &multipartState{cardID: msg.CardID, total: len(msg.Parts), resolved: map[int]bool{}})
			leave()
		}
	}
	mapping := execstate.SMPPMapping{MsgID: msg.MsgID, CampaignID: msg.CampaignID, CardID: msg.CardID, Parts: len(msg.Parts)}

	submitted := 0
	for _, part := range msg.Parts {
		req := &smpp.SubmitRequest{
			MSISDN:      msg.MSISDN,
			DestTON:     msg.TON,
			DestNPI:     msg.NPI,
			ESMClass:    msg.ESMClass,
			ProtocolID:  msg.ProtocolID,
			DataCoding:  msg.DataCoding,
			Payload:     part.Payload,
			RegisterDLR: true,
		}
		err := g.pass(ctx, &msg)
		if errors.Is(err, errDropped) {
			g.multipart.Delete(msg.MsgID)
			g.sent.Delete(msg.MsgID)
			text := err.Error()
			g.log(ctx, pipeline.MessageEvent{MessageID: msg.MsgID, CardID: msg.CardID, CampaignID: msg.CampaignID,
				Event: pipeline.EventNotSent, At: time.Now().UTC(), Status: "send_failed", Error: &text})
			return nil
		}
		submitStart := time.Now()
		var resp *smpp.SubmitResponse
		if err == nil {
			resp, err = g.submit(req)
		}
		if err == nil && resp.Error != nil {
			err = resp.Error
		}
		if err != nil {
			g.telemetry.recordSubmitFailure(ctx, "submit_error")
			switch outcome, backpressure := submitOutcome(err); {
			case backpressure:
				g.stage.Backpressure(ctx)
			case outcome != "":
				g.stage.Count(ctx, outcome)
			}
			handleErr = g.handleSubmitFailure(ctx, &msg, submitted, err, fmt.Errorf("part %d: %w", part.Sequence, err))
			return handleErr
		}
		g.telemetry.recordSubmit(ctx, "ok", time.Since(submitStart))
		m := mapping
		m.Part = part.Sequence
		g.noteSent(&msg, part.Sequence, resp.MessageID) // before a receipt finds the message
		g.correlations.Store(resp.MessageID, &correlationEntry{mapping: &m, expiresAt: time.Now().Add(correlationTTL)})
		submitted++
		// The SMSC's id is kept with the message, so that a receipt still finds
		// it after a restart.
		g.log(ctx, pipeline.MessageEvent{
			MessageID: msg.MsgID, CardID: msg.CardID, CampaignID: msg.CampaignID,
			Event: pipeline.EventAccepted, Part: int16(part.Sequence), Parts: int16(len(msg.Parts)), At: time.Now().UTC(),
			SMPPMessageID: resp.MessageID, Status: "submitted",
		})
		g.logger.Info("SMPP submit ok",
			zap.String("msg_id", msg.MsgID),
			zap.String("smpp_id", resp.MessageID),
			zap.Int("part", part.Sequence),
			zap.Int("total", len(msg.Parts)),
		)
	}

	g.stage.Count(ctx, stagemetrics.Forwarded)

	return nil
}

// ErrNotMine is what Deliver returns for a card of another engine.
var ErrNotMine = errors.New("the card belongs to another engine")

// notMine is the answer to a message for a card that this engine does not own.
type notMine struct{ cardID string }

func (e notMine) Error() string { return ErrNotMine.Error() + ": " + e.cardID }
func (e notMine) Unwrap() error { return ErrNotMine }

// deliverHandler handles a deliver_sm. An error tells the SMSC to send it again.
func (g *InProcessGateway) deliverHandler(d *smpp.Deliver) error {
	ctx := context.Background()
	deadline := time.Now().Add(passOnWait)
	cardID := ""
	for {
		if cardID == "" && !g.owners.Alone() {
			var err error
			if cardID, err = g.cardOf(ctx, d); err != nil {
				return err
			}
			// The SMSC writes the number differently from the card list: the
			// message log knows the message, but only after some seconds.
			if cardID == "" && smpp.IsDLR(d.ESMClass) && g.owners.Offer(ctx, d) {
				return nil
			}
		}
		var err error
		if cardID != "" && !g.owners.Mine(cardID) {
			err = g.owners.PassOn(ctx, cardID, d)
		} else {
			err = g.Deliver(ctx, d)
			var not notMine
			if !errors.As(err, &not) {
				return err
			}
			cardID = not.cardID
		}
		if err == nil || errors.Is(err, cluster.ErrUnreachable) || time.Now().After(deadline) {
			return err
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// cardOf returns the card that a message is from, or "" if only the message log
// can say.
func (g *InProcessGateway) cardOf(ctx context.Context, d *smpp.Deliver) (string, error) {
	if smpp.IsDLR(d.ESMClass) {
		if v, ok := g.correlations.Load(receiptID(d)); ok {
			return v.(*correlationEntry).mapping.CardID, nil
		}
	}
	return g.resolver.LookupCardByMSISDN(ctx, d.SourceAddr)
}

// DeliverOwn handles a receipt if this engine remembers that it sent the
// message.
func (g *InProcessGateway) DeliverOwn(ctx context.Context, d *smpp.Deliver) error {
	if _, ok := g.correlations.Load(receiptID(d)); !ok {
		return ErrNotMine
	}
	return g.Deliver(ctx, d)
}

// receiptID is the SMSC's id of the message that a receipt is for.
func receiptID(d *smpp.Deliver) string {
	if id := d.ReceiptMessageID(); id != "" {
		return id
	}
	if r := smpp.ParseDLRReceipt(string(d.Payload)); r != nil {
		return r.MessageID
	}
	return ""
}

// Deliver handles a deliver_sm for a card of this engine, also one that another
// engine passed on. It returns once the executor has it in hand.
func (g *InProcessGateway) Deliver(ctx context.Context, d *smpp.Deliver) error {
	if smpp.IsDLR(d.ESMClass) {
		return g.handleDLR(ctx, d)
	}
	return g.handleMO(ctx, d)
}

// hand gives the event to a worker.
func (g *InProcessGateway) hand(ctx context.Context, ch chan<- pipeline.CardEvent, event pipeline.CardEvent) error {
	taken := make(chan bool, 1)
	event.Taken = taken
	select {
	case ch <- event:
	case <-ctx.Done():
		return ctx.Err()
	}
	select {
	case mine := <-taken:
		if !mine {
			return notMine{event.CardID}
		}
		return nil
	case <-ctx.Done(): // it may be handled twice then, which does no harm
		return ctx.Err()
	}
}

// handleDLR turns a delivery receipt into a card.dlr_received event. When the
// receipt carries the handset's SMS-DELIVER-REPORT with the card's response
// packet, the event carries that PoR too (PayloadHex), so that the executor
// handles report and PoR in order, as one event.
func (g *InProcessGateway) handleDLR(ctx context.Context, d *smpp.Deliver) error {
	ctx, span := g.telemetry.startSpan(ctx, "inprocess-gateway.handle-dlr")
	defer g.telemetry.finishSpan(span, nil)

	receipt := smpp.ParseDLRReceipt(string(d.Payload))
	if receipt == nil {
		g.logger.Warn("failed to parse DLR receipt", zap.String("payload", string(d.Payload)))
		return nil
	}
	smscID := receiptID(d)
	g.telemetry.recordDLR(ctx, receipt.Status)

	mapping, err := g.lookupCorrelation(ctx, smscID)
	if err != nil {
		return fmt.Errorf("look up MT by SMSC id: %w", err)
	}
	if mapping == nil {
		g.telemetry.recordCorrelationMiss(ctx)
		g.logger.Warn("no MT found for receipt", zap.String("smpp_id", smscID), zap.String("status", receipt.Status))
		return nil
	}
	// The card stays here until the receipt of this part is on its way to the
	// message log: the next owner reads the parts from there.
	leave, ok := g.owners.Enter(mapping.CardID)
	if !ok {
		return notMine{mapping.CardID}
	}

	// The handset's report (TLV 0x1400): for SIM data download its user data
	// is the card's response packet.
	tpdu := d.TLVs[TagDeliverReport]
	var por []byte
	if len(tpdu) > 0 {
		var err error
		if por, err = pipeline.PoRInReport(tpdu, receipt.Status); err != nil {
			g.logger.Warn("undecodable SMS-DELIVER-REPORT in receipt", zap.String("tpdu", hex.EncodeToString(tpdu)), zap.Error(err))
		}
	}

	g.noteReceipt(mapping)
	status, errCode, parts, done := g.recordPartDLR(ctx, mapping, receipt.Status, receipt.ErrorCode, por != nil)
	leave()
	if !done {
		return nil
	}

	event := pipeline.CardEvent{
		Type:          "card.dlr_received",
		EventID:       uuid.New().String(),
		CardID:        mapping.CardID,
		CampaignID:    mapping.CampaignID,
		MsgID:         mapping.MsgID,
		SMPPMessageID: smscID,
		DLRStatus:     status,
		ErrorCode:     errCode,
		MAPError:      mapError(d.TLVs[smpp.TagNetworkErrorCode]),
		Timestamp:     time.Now(),
	}

	if len(tpdu) > 0 {
		event.DeliverReportHex = hex.EncodeToString(tpdu)
	}
	event.ServingNode = servingNode(d.TLVs[TagServingNode])
	if por != nil {
		event.HasPoR = true
		event.PayloadHex = hex.EncodeToString(por)
		event.SourceMSISDN = d.SourceAddr
		event.Transport = "deliver_report"
	}
	err = g.hand(ctx, g.bus.DLRCh, event)
	if err != nil && parts != nil {
		parts.mu.Lock()
		parts.reported = false // the receipt comes again
		parts.mu.Unlock()
	}
	return err
}

// lookupCorrelation finds the MT for an SMSC message id: in memory, then in
// the message log, retrying briefly for a receipt that overtook its submit.
func (g *InProcessGateway) lookupCorrelation(ctx context.Context, smscID string) (*execstate.SMPPMapping, error) {
	deadline := time.Now().Add(correlationWait)
	for {
		if v, ok := g.correlations.Load(smscID); ok {
			e := v.(*correlationEntry)
			g.correlations.Delete(smscID)
			return e.mapping, nil
		}
		m, err := g.coordination.FindMT(ctx, smscID)
		if m != nil && err == nil || time.Now().After(deadline) {
			return m, err
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// handleMO turns an MO (e.g. a PoR in an SMS-SUBMIT from the card) into a
// card.mo_received event for the campaign that holds the card.
func (g *InProcessGateway) handleMO(ctx context.Context, d *smpp.Deliver) error {
	ctx, span := g.telemetry.startSpan(ctx, "inprocess-gateway.handle-mo",
		attribute.String("ota.source_msisdn", d.SourceAddr),
	)
	defer g.telemetry.finishSpan(span, nil)
	g.telemetry.recordMO(ctx)

	cardID, err := g.resolver.LookupCardByMSISDN(ctx, d.SourceAddr)
	if err != nil {
		return fmt.Errorf("card of the MO: %w", err)
	}
	if cardID == "" {
		g.logger.Warn("MO from an unknown number", zap.String("source_msisdn", d.SourceAddr))
		return nil
	}
	if !g.owners.Mine(cardID) { // only the owner knows its campaign
		return notMine{cardID}
	}
	campaignID, err := g.coordination.ActiveCampaign(ctx, cardID)
	if err != nil {
		g.logger.Warn("campaign for MO", zap.String("card_id", cardID), zap.Error(err))
	}
	return g.hand(ctx, g.bus.MOCh, pipeline.CardEvent{
		Type:         "card.mo_received",
		EventID:      uuid.New().String(),
		CardID:       cardID,
		CampaignID:   campaignID,
		SourceMSISDN: d.SourceAddr,
		PayloadHex:   hex.EncodeToString(d.Payload),
		Transport:    "mo_sms",
		Timestamp:    time.Now(),
	})
}

// unanswered reports whether the SMSC may have accepted the message although
// the submit failed: no response came, or the SMSC delivers before it answers
// and does not know the outcome (command_status 0x400, see delivery-retry.md
// of go-smsc).
func unanswered(err error) bool {
	if errors.Is(err, smpp.ErrResponseTimeout) {
		return true
	}
	var se *smpp.StatusError
	return errors.As(err, &se) && (se.ConnectionLost || se.Status == 0x00000400)
}

// notSent reports whether the message did not leave because there is no link.
func notSent(err error) bool { return errors.Is(err, errNoLink) || errors.Is(err, errStopping) }

// submitOutcome classifies a failed submit: back-pressure (the message is
// sent again, it has no outcome yet), a permanent refusal, or another failure.
// A message that did not leave because there is no link has no outcome either.
func submitOutcome(err error) (outcome stagemetrics.Outcome, backpressure bool) {
	if notSent(err) {
		return "", false
	}
	if errors.Is(err, errNoPlace) {
		return "", true
	}
	var se *smpp.StatusError
	if errors.As(err, &se) && !se.ConnectionLost {
		switch {
		case se.Transient(): // throttled, queue full, or a system error: go-smsc answers that while it stops
			return "", true
		case se.Status != 0x00000400:
			return stagemetrics.Rejected, false
		}
	}
	return stagemetrics.Failed, false
}

// mapError returns the MAP error of a network_error_code (network type 3,
// GSM), or 0.
func mapError(nec []byte) int {
	if len(nec) != 3 || nec[0] != 3 {
		return 0
	}
	return int(nec[1])<<8 | int(nec[2])
}

// handleSubmitFailure reports a failed submit. The card needs every part, so
// only an unanswered submit of the last part can have reached it.
func (g *InProcessGateway) handleSubmitFailure(ctx context.Context, msg *pipeline.SendSMSMessage, submittedParts int, cause, submitErr error) error {
	status := pipeline.DLRFailedSubmit
	switch {
	case submittedParts == len(msg.Parts)-1 && unanswered(cause):
		status = pipeline.DLRUnansweredSubmit
	case submittedParts > 0:
		status = pipeline.DLRFailedPartialSubmit
	}
	event := pipeline.CardEvent{
		Type:       "card.dlr_received",
		EventID:    uuid.New().String(),
		CardID:     msg.CardID,
		CampaignID: msg.CampaignID,
		MsgID:      msg.MsgID,
		DLRStatus:  status,
		ErrorCode:  submitErr.Error(),
		Timestamp:  time.Now(),
	}
	_, event.Backpressure = submitOutcome(cause)
	event.NoLink = notSent(cause)
	select {
	case g.bus.DLRCh <- event:
	case <-ctx.Done():
		return ctx.Err()
	}
	g.logger.Warn("submit failed",
		zap.String("msg_id", msg.MsgID),
		zap.String("card_id", msg.CardID),
		zap.String("campaign_id", msg.CampaignID),
		zap.Int("submitted_parts", submittedParts),
		zap.Error(submitErr),
	)
	return nil
}

// ForgetCards drops the receipts of the parts of messages to the cards that gone
// names: other engines have these cards now and get the next receipts.
func (g *InProcessGateway) ForgetCards(gone func(cardID string) bool) {
	g.multipart.Range(func(id, state any) bool {
		if gone(state.(*multipartState).cardID) {
			g.multipart.Delete(id)
		}
		return true
	})
	g.sent.Range(func(id, s any) bool {
		if gone(s.(*sentParts).cardID) {
			g.sent.Delete(id)
		}
		return true
	})
}

// recordPartDLR records the receipt of one part and returns the outcome of the
// message, once: when the last part is resolved, or as soon as one receipt
// settles it. The card needs every part, so one part that was not delivered
// means that the message was not, and the card's response packet means that it
// was. Otherwise one unknown part makes the message unknown. A single-part
// message has the outcome of its part, and no multipartState.
func (g *InProcessGateway) recordPartDLR(ctx context.Context, m *execstate.SMPPMapping, status, errCode string, hasPoR bool) (string, string, *multipartState, bool) {
	if m.Parts <= 1 {
		return status, errCode, nil, true
	}
	val, ok := g.multipart.Load(m.MsgID)
	if !ok {
		val, _ = g.multipart.LoadOrStore(m.MsgID, g.storedParts(ctx, m))
	}
	state := val.(*multipartState)
	g.log(ctx, pipeline.MessageEvent{
		MessageID: m.MsgID, CardID: m.CardID, CampaignID: m.CampaignID,
		Event: pipeline.EventPartReceipt, Part: int16(m.Part), At: time.Now().UTC(), DLRStatus: status, Error: &errCode,
	})
	state.mu.Lock()
	defer state.mu.Unlock()
	state.add(m.Part, status, errCode)
	if len(state.resolved) >= state.total {
		g.multipart.Delete(m.MsgID)
	}
	if hasPoR {
		state.reported = true
		return status, errCode, state, true
	}
	if state.reported || len(state.resolved) < state.total && !pipeline.NotDelivered(status) {
		return "", "", nil, false
	}
	state.reported = true
	return state.status, state.errCode, state, true
}

// storedParts is the state of a message sent before a restart, from the
// receipts of its parts in the message log. Whether the outcome of a failed
// part got as far as the card is not known, so the next receipt reports it
// again: the executor leaves out what the card already has.
func (g *InProcessGateway) storedParts(ctx context.Context, m *execstate.SMPPMapping) *multipartState {
	state := &multipartState{cardID: m.CardID, total: m.Parts, resolved: map[int]bool{}}
	receipts, err := g.coordination.PartReceipts(ctx, m.MsgID)
	if err != nil {
		g.logger.Warn("read the receipts of the message's parts", zap.String("msg_id", m.MsgID), zap.Error(err))
	}
	for _, r := range receipts {
		state.add(r.Part, r.Status, r.ErrorCode)
	}
	return state
}

// log queues an event for the message log, waiting for room.
func (g *InProcessGateway) log(ctx context.Context, ev pipeline.MessageEvent) {
	if g.bus.MessageLogOff {
		return
	}
	select {
	case g.bus.MessageLog.For(ev.MessageID) <- ev:
	case <-ctx.Done():
	}
}

// rank orders receipt statuses by how much one part decides.
func rank(status string) int {
	switch {
	case status == "DELIVRD":
		return 0
	case pipeline.NotDelivered(status):
		return 2
	}
	return 1
}

// cleanupCorrelations removes expired correlation entries.
func (g *InProcessGateway) cleanupCorrelations(ctx context.Context) {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			now := time.Now()
			g.sent.Range(func(id, s any) bool {
				if now.Sub(s.(*sentParts).at) > correlationTTL {
					g.sent.Delete(id)
				}
				return true
			})
			g.correlations.Range(func(key, value any) bool {
				if e, ok := value.(*correlationEntry); !ok || now.After(e.expiresAt) {
					g.correlations.Delete(key)
				}
				return true
			})
		}
	}
}

// servingNode reads TLV 0x1402: the digits of the global title, at most 15.
func servingNode(v []byte) string {
	b := make([]byte, 0, len(v))
	for _, c := range v {
		if c >= '0' && c <= '9' {
			b = append(b, c)
		}
	}
	if len(b) > 15 {
		return ""
	}
	return string(b)
}
