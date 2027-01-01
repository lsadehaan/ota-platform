package pipeline

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

// The link's cap paces all campaigns together, also those without a
// throttle, and a campaign's own throttle still applies under it.
func TestThrottleCap(t *testing.T) {
	th := NewThrottle()
	th.SetCap(10)
	if th.Cap() != 10 {
		t.Fatalf("cap %d", th.Cap())
	}
	var last time.Duration
	for i := range 6 {
		c := "a"
		if i%2 == 1 {
			c = "b" // no throttle of its own
		}
		last = th.Reserve(c, 1, 0)
	}
	if last < 450*time.Millisecond || last > 550*time.Millisecond {
		t.Fatalf("sixth slot of two campaigns under a 10/s cap in %v, want about 500ms", last)
	}
	th.SetCap(0)
	if th.Cap() != 0 {
		t.Fatal("cap not removed")
	}
	for range 5 {
		if d := th.Reserve("b", 1, 0); d != 0 {
			t.Fatalf("without a cap: delay %v", d)
		}
	}
	// The slower of the two decides.
	th.SetCap(1000)
	th.Set("a", 5)
	for range 3 {
		last = th.Reserve("a", 1, 0)
	}
	if last < 350*time.Millisecond {
		t.Fatalf("campaign at 5/s under a 1000/s cap: third slot in %v", last)
	}
}

func mustWindow(t *testing.T, js string) *SendWindow {
	t.Helper()
	w, err := ParseSendWindow(json.RawMessage(js))
	if err != nil {
		t.Fatalf("%s: %v", js, err)
	}
	return w
}

func TestSendWindowParse(t *testing.T) {
	if w, err := ParseSendWindow(nil); w != nil || err != nil {
		t.Fatal("no window")
	}
	if w, err := ParseSendWindow(json.RawMessage("null")); w != nil || err != nil {
		t.Fatal("null window")
	}
	for _, bad := range []string{
		`{"start":"8:00","end":"20:00","time_zone":"UTC"}`,
		`{"start":"08:00","end":"24:00","time_zone":"UTC"}`,
		`{"start":"08:00","end":"08:00","time_zone":"UTC"}`,
		`{"start":"08:00","end":"20:00","time_zone":""}`,
		`{"start":"08:00","end":"20:00","time_zone":"Mars/Olympus"}`,
		`{"start":"08:00","end":"20:00","time_zone":"UTC","days":[0]}`,
		`{"start":"08:00","end":"20:00","time_zone":"UTC","days":[8]}`,
		`[]`,
	} {
		if _, err := ParseSendWindow(json.RawMessage(bad)); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	w := mustWindow(t, `{"start":"08:00","end":"20:00","time_zone":"Europe/Lisbon","days":[5,1,1,2]}`)
	if string(w.JSON()) != `{"start":"08:00","end":"20:00","time_zone":"Europe/Lisbon","days":[1,2,5]}` {
		t.Fatalf("normalised: %s", w.JSON())
	}
	if w.String() != "08:00–20:00 Europe/Lisbon, Mon Tue Fri" {
		t.Fatalf("text: %s", w.String())
	}
	if all := mustWindow(t, `{"start":"08:00","end":"20:00","time_zone":"UTC","days":[1,2,3,4,5,6,7]}`); all.Days != nil {
		t.Fatal("seven days should be every day")
	}
}

func TestSendWindowState(t *testing.T) {
	at := func(s string) time.Time {
		tm, err := time.Parse(time.RFC3339, s)
		if err != nil {
			t.Fatal(err)
		}
		return tm
	}
	// Weekdays 08:00-20:00 in Lisbon (UTC+0 in December).
	w := mustWindow(t, `{"start":"08:00","end":"20:00","time_zone":"Europe/Lisbon","days":[1,2,3,4,5]}`)
	cases := []struct {
		now  string
		open bool
		next string
	}{
		{"2026-12-14T09:00:00Z", true, "2026-12-14T20:00:00Z"},  // Monday morning
		{"2026-12-14T07:59:00Z", false, "2026-12-14T08:00:00Z"}, // before opening
		{"2026-12-14T20:00:00Z", false, "2026-12-15T08:00:00Z"}, // closing time
		{"2026-12-18T21:00:00Z", false, "2026-12-21T08:00:00Z"}, // Friday night to Monday
		{"2026-12-19T12:00:00Z", false, "2026-12-21T08:00:00Z"}, // Saturday
	}
	for _, c := range cases {
		open, next := w.State(at(c.now))
		if open != c.open || !next.Equal(at(c.next)) {
			t.Errorf("%s: open %v next %s, want %v %s", c.now, open, next.UTC().Format(time.RFC3339), c.open, c.next)
		}
	}
	// Overnight 22:00-06:00 in São Paulo (UTC-3), Friday nights only.
	n := mustWindow(t, `{"start":"22:00","end":"06:00","time_zone":"America/Sao_Paulo","days":[5]}`)
	for _, c := range []struct {
		now  string
		open bool
		next string
	}{
		{"2026-12-19T03:00:00Z", true, "2026-12-19T09:00:00Z"},  // Saturday 00:00 local, Friday's window
		{"2026-12-19T10:00:00Z", false, "2026-12-26T01:00:00Z"}, // Saturday 07:00 local
	} {
		open, next := n.State(at(c.now))
		if open != c.open || !next.Equal(at(c.next)) {
			t.Errorf("overnight %s: open %v next %s, want %v %s", c.now, open, next.UTC().Format(time.RFC3339), c.open, c.next)
		}
	}
}

// The registry holds a campaign outside its window and lets it through when
// the window opens or is removed.
func TestSendWindows(t *testing.T) {
	s := NewSendWindows()
	now := time.Date(2026, 12, 14, 7, 59, 59, 0, time.UTC)
	s.now = func() time.Time { return now }
	if closed, _ := s.Closed("c"); closed {
		t.Fatal("a campaign without a window is closed")
	}
	s.Set("c", mustWindow(t, `{"start":"08:00","end":"20:00","time_zone":"UTC"}`))
	closed, until := s.Closed("c")
	if !closed || !until.Equal(now.Add(time.Second)) {
		t.Fatalf("closed %v until %s", closed, until)
	}
	now = now.Add(2 * time.Hour)
	if closed, _ := s.Closed("c"); closed {
		t.Fatal("closed inside the window")
	}
	now = now.Add(13 * time.Hour)
	closed, until = s.Closed("c")
	if !closed || !until.Equal(now.Add(windowRecheck)) {
		t.Fatalf("a long wait is rechecked after %v: until %s", windowRecheck, until)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- s.Wait(ctx, "c") }()
	cancel()
	if err := <-done; err == nil {
		t.Fatal("Wait ignored the context")
	}
	s.Forget("c")
	if err := s.Wait(context.Background(), "c"); err != nil {
		t.Fatal(err)
	}
	var none *SendWindows
	if closed, _ := none.Closed("c"); closed {
		t.Fatal("a nil registry holds campaigns")
	}
}
