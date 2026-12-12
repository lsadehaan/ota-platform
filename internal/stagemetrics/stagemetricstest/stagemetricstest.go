// Package stagemetricstest reads the stage metrics in tests.
package stagemetricstest

import (
	"context"
	"testing"

	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"ota-platform/internal/stagemetrics"
)

// Values are the stage series at one collection.
type Values struct {
	Messages     map[stagemetrics.Outcome]int64
	Backpressure int64
	Gauges       map[string]int64
}

// Reader is a meter provider with a manual reader.
type Reader struct {
	t        *testing.T
	reader   *sdkmetric.ManualReader
	Provider *sdkmetric.MeterProvider
}

// NewReader creates a meter provider that the test reads by hand.
func NewReader(t *testing.T) *Reader {
	r := sdkmetric.NewManualReader()
	return &Reader{t: t, reader: r, Provider: sdkmetric.NewMeterProvider(sdkmetric.WithReader(r))}
}

// New returns a recorder and a function that reads its counters.
func New(t *testing.T) (*stagemetrics.Recorder, func() Values) {
	t.Helper()
	r := NewReader(t)
	rec, err := stagemetrics.New(r.Provider.Meter("test"))
	if err != nil {
		t.Fatal(err)
	}
	return rec, r.Read
}

// Read collects the stage series. Every series must carry stage="ota_engine".
func (r *Reader) Read() Values {
	r.t.Helper()
	var rm metricdata.ResourceMetrics
	if err := r.reader.Collect(context.Background(), &rm); err != nil {
		r.t.Fatal(err)
	}
	v := Values{Messages: map[stagemetrics.Outcome]int64{}, Gauges: map[string]int64{}}
	for _, sm := range rm.ScopeMetrics {
		for _, m := range sm.Metrics {
			var points []metricdata.DataPoint[int64]
			switch d := m.Data.(type) {
			case metricdata.Sum[int64]:
				points = d.DataPoints
			case metricdata.Gauge[int64]:
				points = d.DataPoints
			default:
				continue
			}
			for _, p := range points {
				if s, _ := p.Attributes.Value(attribute.Key("stage")); s.AsString() != stagemetrics.Stage {
					r.t.Errorf("%s: stage label %q", m.Name, s.AsString())
				}
				switch m.Name {
				case "pipeline_stage_messages":
					o, _ := p.Attributes.Value(attribute.Key("outcome"))
					v.Messages[stagemetrics.Outcome(o.AsString())] += p.Value
				case "pipeline_stage_backpressure_received":
					v.Backpressure += p.Value
				default:
					v.Gauges[m.Name] = p.Value
				}
			}
		}
	}
	return v
}
