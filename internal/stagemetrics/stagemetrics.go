// Package stagemetrics reports the engine as one stage of the SMS chain:
// how full it is and how its messages ended, under names that every stage of
// the chain uses (pipeline_stage_*). The collector turns the instruments into
// Prometheus series; the counters get their _total there, and the instance
// label comes from the resource attribute service.instance.id.
package stagemetrics

import (
	"context"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// Stage is the value of the stage label.
const Stage = "ota_engine"

// Outcome says how one SMS ended at this stage.
type Outcome string

const (
	// Forwarded: the SMSC took the SMS. Its receipt or PoR later adds one of
	// the outcomes below for the same SMS.
	Forwarded Outcome = "forwarded"
	// Delivered: a receipt said delivered, or the card answered.
	Delivered Outcome = "delivered"
	// UnknownSubscriber: the receipt carries MAP error 1.
	UnknownSubscriber Outcome = "unknown_subscriber"
	// AbsentSubscriber: the receipt carries MAP error 5, 6 or 27.
	AbsentSubscriber Outcome = "absent_subscriber"
	// NoPoR: the command expected an answer from the card and none came in time.
	NoPoR Outcome = "no_por"
	// Rejected: the SMSC refused the submit for good (policy or validation).
	Rejected Outcome = "rejected"
	// Failed: any other error, including a submit or receipt without a known outcome.
	Failed Outcome = "failed"
)

// Outcomes are all outcomes the engine reports.
var Outcomes = []Outcome{Forwarded, Delivered, UnknownSubscriber, AbsentSubscriber, NoPoR, Rejected, Failed}

// Recorder counts outcomes and back-pressure.
type Recorder struct {
	messages     metric.Int64Counter
	backpressure metric.Int64Counter
	stage        attribute.KeyValue
}

// New creates the counters on the meter, every outcome at 0.
func New(meter metric.Meter) (*Recorder, error) {
	messages, err := meter.Int64Counter("pipeline_stage_messages",
		metric.WithDescription("SMS by how they ended at the engine: forwarded when the SMSC took them, then one result each from the receipt or the card's answer"))
	if err != nil {
		return nil, err
	}
	backpressure, err := meter.Int64Counter("pipeline_stage_backpressure_received",
		metric.WithDescription("Submits the SMSC refused with ESME_RTHROTTLED, ESME_RMSGQFUL or ESME_RSYSERR"))
	if err != nil {
		return nil, err
	}
	r := &Recorder{messages: messages, backpressure: backpressure, stage: attribute.String("stage", Stage)}
	ctx := context.Background()
	for _, o := range Outcomes {
		r.messages.Add(ctx, 0, metric.WithAttributes(r.stage, attribute.String("outcome", string(o))))
	}
	r.backpressure.Add(ctx, 0, metric.WithAttributes(r.stage))
	return r, nil
}

// Count counts one SMS with this outcome. A nil Recorder counts nothing.
func (r *Recorder) Count(ctx context.Context, o Outcome) {
	if r == nil {
		return
	}
	r.messages.Add(ctx, 1, metric.WithAttributes(r.stage, attribute.String("outcome", string(o))))
}

// Backpressure counts one refusal with back-pressure from the SMSC.
func (r *Recorder) Backpressure(ctx context.Context) {
	if r == nil {
		return
	}
	r.backpressure.Add(ctx, 1, metric.WithAttributes(r.stage))
}

// Fill reads how full the engine is. Each function is called at every
// collection.
type Fill struct {
	// Inflight: SMS parts sent to the SMSC without submit_sm_resp yet (SMPP
	// window in use).
	Inflight func() int64
	// Capacity: the SMPP window times the connections.
	Capacity func() int64
	// RateLimit: the sum of the throttles of the running campaigns, 0 if
	// none runs or one runs without a throttle.
	RateLimit func() int64
	// QueueDepth: SMS held back by a campaign throttle or built and waiting
	// for the SMPP transport.
	QueueDepth func() int64
}

// RegisterFill registers the four gauges.
func RegisterFill(meter metric.Meter, f Fill) error {
	type gauge struct {
		name, help string
		read       func() int64
	}
	gauges := []gauge{
		{"pipeline_stage_inflight", "SMS parts sent to the SMSC and not answered yet (SMPP window in use)", f.Inflight},
		{"pipeline_stage_capacity", "SMPP window of the engine: window size times connections", f.Capacity},
		{"pipeline_stage_rate_limit_per_second", "Sum of throttle_sms_per_sec of the running campaigns; 0 if none runs or one runs without a throttle", f.RateLimit},
		{"pipeline_stage_queue_depth", "SMS waiting: held back by a campaign throttle, or built and waiting for the SMPP transport", f.QueueDepth},
	}
	stage := metric.WithAttributes(attribute.String("stage", Stage))
	for _, g := range gauges {
		read := g.read
		if _, err := meter.Int64ObservableGauge(g.name, metric.WithDescription(g.help),
			metric.WithInt64Callback(func(_ context.Context, o metric.Int64Observer) error {
				o.Observe(read(), stage)
				return nil
			})); err != nil {
			return err
		}
	}
	return nil
}

// ReceiptOutcome is the outcome of a receipt that does not confirm the
// delivery, from the MAP error in its network_error_code (0: none).
func ReceiptOutcome(mapError int) Outcome {
	switch mapError {
	case 1:
		return UnknownSubscriber
	case 5, 6, 27:
		return AbsentSubscriber
	}
	return Failed
}

// CombinedRate is the rate ceiling of the running campaigns from their
// throttles (nil: no throttle): their sum, or 0 when there is no campaign or
// one has no throttle.
func CombinedRate(throttles []*int) int64 {
	var sum int64
	for _, t := range throttles {
		if t == nil || *t <= 0 {
			return 0
		}
		sum += int64(*t)
	}
	return sum
}

// CappedRate is the combined rate under the SMSC link's cap (0: none).
func CappedRate(combined int64, linkCap int) int64 {
	if linkCap <= 0 {
		return combined
	}
	if combined == 0 || combined > int64(linkCap) {
		return int64(linkCap)
	}
	return combined
}
