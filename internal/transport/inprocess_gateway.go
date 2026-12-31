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
	"ota-platform/internal/execstate"
	"ota-platform/internal/pipeline"
	"ota-platform/internal/stagemetrics"
	"ota-platform/pkg/gsm0348"
	"ota-platform/pkg/smsframe"
)

const correlationTTL = 30 * time.Minute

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
type InProcessGateway struct {
	smppPool     SMPPClient
	bus          *pipeline.Bus
	correlations sync.Map // smppMsgID -> *correlationEntry
	multipart    sync.Map // msgID -> *multipartState
	resolver     MSISDNResolver
	coordination CoordinationStore
	logger       *zap.Logger
	telemetry    *gatewayTelemetry
	stage        *stagemetrics.Recorder
	window       int // SMPP window size times connections
	link         LinkConfig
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
	resolver MSISDNResolver,
	logger *zap.Logger,
) *InProcessGateway {
	g := &InProcessGateway{
		bus:          bus,
		coordination: coordination,
		resolver:     resolver,
		logger:       logger,
		telemetry:    newGatewayTelemetry(logger),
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
	g.smppPool = smpp.NewPool(smppConfig, poolConfig, g.deliverHandler, logger.Named("smpp-pool"))
	return g
}

// Start connects the SMPP pool and starts background cleanup. If the SMSC
// cannot be reached yet, it keeps trying every few seconds in the background;
// until then submits fail and the cards are resent or failed as usual.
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
	return g.smppPool.Close()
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

	if len(msg.Parts) > 1 {
		g.multipart.Store(msg.MsgID, &multipartState{total: len(msg.Parts), resolved: map[int]bool{}})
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
		submitStart := time.Now()
		resp, err := g.smppPool.Submit(req)
		if err == nil && resp.Error != nil {
			err = resp.Error
		}
		if err != nil {
			g.telemetry.recordSubmitFailure(ctx, "submit_error")
			if outcome, backpressure := submitOutcome(err); backpressure {
				g.stage.Backpressure(ctx)
			} else {
				g.stage.Count(ctx, outcome)
			}
			handleErr = g.handleSubmitFailure(ctx, &msg, submitted, err, fmt.Errorf("part %d: %w", part.Sequence, err))
			return handleErr
		}
		g.telemetry.recordSubmit(ctx, "ok", time.Since(submitStart))
		m := mapping
		m.Part = part.Sequence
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

// deliverHandler classifies a deliver_sm as receipt or MO.
func (g *InProcessGateway) deliverHandler(d *smpp.Deliver) error {
	if smpp.IsDLR(d.ESMClass) {
		g.handleDLR(d)
	} else {
		g.handleMO(d)
	}
	return nil
}

// handleDLR turns a delivery receipt into a card.dlr_received event. When the
// receipt carries the handset's SMS-DELIVER-REPORT with the card's response
// packet, the event carries that PoR too (PayloadHex), so that the executor
// handles report and PoR in order, as one event.
func (g *InProcessGateway) handleDLR(d *smpp.Deliver) {
	ctx := context.Background()
	ctx, span := g.telemetry.startSpan(ctx, "inprocess-gateway.handle-dlr")
	defer g.telemetry.finishSpan(span, nil)

	receipt := smpp.ParseDLRReceipt(string(d.Payload))
	if receipt == nil {
		g.logger.Warn("failed to parse DLR receipt", zap.String("payload", string(d.Payload)))
		return
	}
	smscID := d.ReceiptMessageID()
	if smscID == "" {
		smscID = receipt.MessageID
	}
	g.telemetry.recordDLR(ctx, receipt.Status)

	mapping := g.lookupCorrelation(ctx, smscID)
	if mapping == nil {
		g.telemetry.recordCorrelationMiss(ctx)
		g.logger.Warn("no MT found for receipt", zap.String("smpp_id", smscID), zap.String("status", receipt.Status))
		return
	}

	// The handset's report (TLV 0x1400): for SIM data download its user data
	// is the card's response packet.
	tpdu := d.TLVs[TagDeliverReport]
	var por []byte
	if len(tpdu) > 0 {
		rep, err := smsframe.ParseDeliverReport(tpdu, receipt.Status != "DELIVRD")
		if err != nil {
			g.logger.Warn("undecodable SMS-DELIVER-REPORT in receipt", zap.String("tpdu", hex.EncodeToString(tpdu)), zap.Error(err))
		} else if udh, _ := gsm0348.SplitResponseUD(rep.UD); udh != nil {
			// TS 31.115 4.1: a response packet from the UICC may arrive
			// without TP-UDHI; it is treated as if the bit were set.
			por = rep.UD
		}
	}

	status, errCode, done := g.recordPartDLR(ctx, mapping, receipt.Status, receipt.ErrorCode, por != nil)
	if !done {
		return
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
	g.bus.DLRCh <- event
}

// lookupCorrelation finds the MT for an SMSC message id: in memory, then in
// the message log, retrying briefly for a receipt that overtook its submit.
func (g *InProcessGateway) lookupCorrelation(ctx context.Context, smscID string) *execstate.SMPPMapping {
	deadline := time.Now().Add(correlationWait)
	for {
		if v, ok := g.correlations.Load(smscID); ok {
			e := v.(*correlationEntry)
			g.correlations.Delete(smscID)
			return e.mapping
		}
		if m, err := g.coordination.FindMT(ctx, smscID); err != nil {
			g.logger.Warn("look up MT by SMSC id", zap.String("smpp_id", smscID), zap.Error(err))
		} else if m != nil {
			return m
		}
		if time.Now().After(deadline) {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// handleMO turns an MO (e.g. a PoR in an SMS-SUBMIT from the card) into a
// card.mo_received event for the campaign that holds the card.
func (g *InProcessGateway) handleMO(d *smpp.Deliver) {
	ctx := context.Background()
	ctx, span := g.telemetry.startSpan(ctx, "inprocess-gateway.handle-mo",
		attribute.String("ota.source_msisdn", d.SourceAddr),
	)
	defer g.telemetry.finishSpan(span, nil)
	g.telemetry.recordMO(ctx)

	cardID, err := g.resolver.LookupCardByMSISDN(ctx, d.SourceAddr)
	if err != nil {
		g.logger.Warn("failed to resolve MO source", zap.String("source_msisdn", d.SourceAddr), zap.Error(err))
		return
	}
	if cardID == "" {
		g.logger.Warn("MO from an unknown number", zap.String("source_msisdn", d.SourceAddr))
		return
	}
	campaignID, err := g.coordination.ActiveCampaign(ctx, cardID)
	if err != nil {
		g.logger.Warn("campaign for MO", zap.String("card_id", cardID), zap.Error(err))
	}
	g.bus.MOCh <- pipeline.CardEvent{
		Type:         "card.mo_received",
		EventID:      uuid.New().String(),
		CardID:       cardID,
		CampaignID:   campaignID,
		SourceMSISDN: d.SourceAddr,
		PayloadHex:   hex.EncodeToString(d.Payload),
		Transport:    "mo_sms",
		Timestamp:    time.Now(),
	}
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

// submitOutcome classifies a failed submit: back-pressure (the message is
// sent again, it has no outcome yet), a permanent refusal, or another failure.
func submitOutcome(err error) (outcome stagemetrics.Outcome, backpressure bool) {
	var se *smpp.StatusError
	if errors.As(err, &se) && !se.ConnectionLost {
		switch {
		case se.Status == smpp.StatusThrottled, se.Status == smpp.StatusMsgQFull:
			return "", true
		case se.Status != 0x00000400 && !se.Transient():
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

// recordPartDLR records the receipt of one part and returns the outcome of the
// message, once: when the last part is resolved, or as soon as one receipt
// settles it. The card needs every part, so one part that was not delivered
// means that the message was not, and the card's response packet means that it
// was. Otherwise one unknown part makes the message unknown. A single-part
// message has the outcome of its part.
func (g *InProcessGateway) recordPartDLR(ctx context.Context, m *execstate.SMPPMapping, status, errCode string, hasPoR bool) (string, string, bool) {
	if m.Parts <= 1 {
		return status, errCode, true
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
		return status, errCode, true
	}
	if state.reported || len(state.resolved) < state.total && !pipeline.NotDelivered(status) {
		return "", "", false
	}
	state.reported = true
	return state.status, state.errCode, true
}

// storedParts is the state of a message sent before a restart, from the
// receipts of its parts in the message log. Whether the outcome of a failed
// part got as far as the card is not known, so the next receipt reports it
// again: the executor leaves out what the card already has.
func (g *InProcessGateway) storedParts(ctx context.Context, m *execstate.SMPPMapping) *multipartState {
	state := &multipartState{total: m.Parts, resolved: map[int]bool{}}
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
