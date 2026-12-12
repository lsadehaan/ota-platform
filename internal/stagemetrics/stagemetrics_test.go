package stagemetrics_test

import (
	"context"
	"testing"

	"ota-platform/internal/stagemetrics"
	"ota-platform/internal/stagemetrics/stagemetricstest"
)

func TestEveryOutcomeStartsAtZero(t *testing.T) {
	_, read := stagemetricstest.New(t)
	v := read()
	if len(v.Messages) != len(stagemetrics.Outcomes) {
		t.Fatalf("outcomes %v, want all of %v", v.Messages, stagemetrics.Outcomes)
	}
	for o, n := range v.Messages {
		if n != 0 {
			t.Errorf("%s = %d", o, n)
		}
	}
}

func TestCount(t *testing.T) {
	rec, read := stagemetricstest.New(t)
	ctx := context.Background()
	rec.Count(ctx, stagemetrics.Forwarded)
	rec.Count(ctx, stagemetrics.Forwarded)
	rec.Count(ctx, stagemetrics.NoPoR)
	rec.Backpressure(ctx)
	v := read()
	if v.Messages[stagemetrics.Forwarded] != 2 || v.Messages[stagemetrics.NoPoR] != 1 || v.Backpressure != 1 {
		t.Fatalf("values %+v", v)
	}
	var none *stagemetrics.Recorder
	none.Count(ctx, stagemetrics.Failed) // a nil recorder counts nothing
	none.Backpressure(ctx)
}

func TestRegisterFill(t *testing.T) {
	r := stagemetricstest.NewReader(t)
	inflight := int64(7)
	if err := stagemetrics.RegisterFill(r.Provider.Meter("test"), stagemetrics.Fill{
		Inflight:   func() int64 { return inflight },
		Capacity:   func() int64 { return 50 },
		RateLimit:  func() int64 { return 100 },
		QueueDepth: func() int64 { return 3 },
	}); err != nil {
		t.Fatal(err)
	}
	want := map[string]int64{"pipeline_stage_inflight": 7, "pipeline_stage_capacity": 50,
		"pipeline_stage_rate_limit_per_second": 100, "pipeline_stage_queue_depth": 3}
	got := r.Read().Gauges
	for k, w := range want {
		if got[k] != w {
			t.Errorf("%s = %d, want %d", k, got[k], w)
		}
	}
	inflight = 9
	if got := r.Read().Gauges["pipeline_stage_inflight"]; got != 9 {
		t.Errorf("inflight after change = %d", got)
	}
}

func TestReceiptOutcome(t *testing.T) {
	for mapErr, want := range map[int]stagemetrics.Outcome{
		0: stagemetrics.Failed, 1: stagemetrics.UnknownSubscriber, 5: stagemetrics.AbsentSubscriber,
		6: stagemetrics.AbsentSubscriber, 27: stagemetrics.AbsentSubscriber, 34: stagemetrics.Failed,
	} {
		if got := stagemetrics.ReceiptOutcome(mapErr); got != want {
			t.Errorf("MAP error %d: %s, want %s", mapErr, got, want)
		}
	}
}

func TestCombinedRate(t *testing.T) {
	n := func(v int) *int { return &v }
	for _, c := range []struct {
		name string
		in   []*int
		want int64
	}{
		{"none running", nil, 0},
		{"one throttled", []*int{n(100)}, 100},
		{"two throttled", []*int{n(100), n(50)}, 150},
		{"one without throttle", []*int{n(100), nil}, 0},
	} {
		if got := stagemetrics.CombinedRate(c.in); got != c.want {
			t.Errorf("%s: %d, want %d", c.name, got, c.want)
		}
	}
}
