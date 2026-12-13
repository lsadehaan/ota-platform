package pipeline

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// SendWindow is when a campaign may send: from Start to End (HH:MM) in its
// time zone, on Days (ISO weekdays, 1 Monday … 7 Sunday; empty: every day).
// An End before Start runs past midnight; Days names the day the window
// opens. Outside the window the campaign's new SMS wait; answers and receipts
// of SMS already sent still come in.
type SendWindow struct {
	Start    string `json:"start"`
	End      string `json:"end"`
	TimeZone string `json:"time_zone"`
	Days     []int  `json:"days,omitempty"`

	loc    *time.Location
	from   int // minutes after midnight
	length int // minutes
}

// ParseSendWindow decodes and checks a stored or requested window; null or
// empty is no window (nil).
func ParseSendWindow(raw json.RawMessage) (*SendWindow, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var w SendWindow
	if err := json.Unmarshal(raw, &w); err != nil {
		return nil, fmt.Errorf("send_window must be {start, end, time_zone, days}: %v", err)
	}
	if err := w.check(); err != nil {
		return nil, err
	}
	return &w, nil
}

// JSON is the window as stored (normalised days).
func (w *SendWindow) JSON() json.RawMessage {
	b, _ := json.Marshal(w)
	return b
}

func clockMinutes(s string) (int, bool) {
	h, m, ok := strings.Cut(s, ":")
	if !ok || len(h) != 2 || len(m) != 2 {
		return 0, false
	}
	hh, err1 := strconv.Atoi(h)
	mm, err2 := strconv.Atoi(m)
	if err1 != nil || err2 != nil || hh < 0 || hh > 23 || mm < 0 || mm > 59 {
		return 0, false
	}
	return hh*60 + mm, true
}

// check validates the window and prepares it for State.
func (w *SendWindow) check() error {
	from, ok := clockMinutes(w.Start)
	if !ok {
		return fmt.Errorf("send_window.start must be a time HH:MM, not %q", w.Start)
	}
	to, ok := clockMinutes(w.End)
	if !ok {
		return fmt.Errorf("send_window.end must be a time HH:MM, not %q", w.End)
	}
	if from == to {
		return fmt.Errorf("send_window.start and end are the same; leave the window out to send at any time")
	}
	if strings.TrimSpace(w.TimeZone) == "" {
		return fmt.Errorf("send_window.time_zone is required (e.g. Europe/Lisbon or UTC)")
	}
	loc, err := time.LoadLocation(w.TimeZone)
	if err != nil {
		return fmt.Errorf("send_window.time_zone %q is not a known time zone", w.TimeZone)
	}
	days := slices.Clone(w.Days)
	slices.Sort(days)
	days = slices.Compact(days)
	for _, d := range days {
		if d < 1 || d > 7 {
			return fmt.Errorf("send_window.days are 1 (Monday) to 7 (Sunday), not %d", d)
		}
	}
	if len(days) == 7 {
		days = nil
	}
	w.Days, w.loc, w.from = days, loc, from
	w.length = ((to-from)%1440 + 1440) % 1440
	return nil
}

func isoWeekday(t time.Time) int {
	if d := int(t.Weekday()); d != 0 {
		return d
	}
	return 7
}

// State says whether the window is open at now and when that changes: the
// time it closes when open, the next time it opens when closed.
func (w *SendWindow) State(now time.Time) (open bool, next time.Time) {
	local := now.In(w.loc)
	y, m, d := local.Date()
	var nextOpen time.Time
	// Yesterday's window may still be open after midnight; eight days ahead
	// covers every weekday.
	for i := -1; i <= 8; i++ {
		day := time.Date(y, m, d+i, 0, 0, 0, 0, w.loc)
		if len(w.Days) > 0 && !slices.Contains(w.Days, isoWeekday(day)) {
			continue
		}
		from := time.Date(y, m, d+i, w.from/60, w.from%60, 0, 0, w.loc)
		to := from.Add(time.Duration(w.length) * time.Minute)
		if !now.Before(from) && now.Before(to) {
			return true, to
		}
		if from.After(now) && (nextOpen.IsZero() || from.Before(nextOpen)) {
			nextOpen = from
		}
	}
	return false, nextOpen
}

// String is the window for people: "08:00–20:00 Europe/Lisbon, Mon Tue".
func (w *SendWindow) String() string {
	s := w.Start + "–" + w.End + " " + w.TimeZone
	if len(w.Days) > 0 {
		names := []string{"", "Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun"}
		parts := make([]string, len(w.Days))
		for i, d := range w.Days {
			parts[i] = names[d]
		}
		s += ", " + strings.Join(parts, " ")
	}
	return s
}

// SendWindows holds the send windows of the running campaigns. The engine
// reads them every few seconds and the API sets a changed one at once; the
// planner waits at a closed window before it hands a card to the executor,
// and the executor defers the campaign's activations while it is closed.
type SendWindows struct {
	mu      sync.Mutex
	windows map[string]*SendWindow // nil value: the campaign sends at any time
	now     func() time.Time
}

// NewSendWindows creates an empty registry.
func NewSendWindows() *SendWindows {
	return &SendWindows{windows: map[string]*SendWindow{}, now: time.Now}
}

// windowRecheck bounds a wait, so a changed window applies within it.
const windowRecheck = 30 * time.Second

// Set sets the campaign's window (nil: none).
func (s *SendWindows) Set(campaignID string, w *SendWindow) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.windows[campaignID] = w
	s.mu.Unlock()
}

// Forget drops the campaign (it ended).
func (s *SendWindows) Forget(campaignID string) {
	if s == nil {
		return
	}
	s.mu.Lock()
	delete(s.windows, campaignID)
	s.mu.Unlock()
}

// Closed says whether the campaign must hold its SMS now, and when to look
// again: when the window opens, at most windowRecheck ahead.
func (s *SendWindows) Closed(campaignID string) (closed bool, recheck time.Time) {
	if s == nil {
		return false, time.Time{}
	}
	s.mu.Lock()
	w := s.windows[campaignID]
	now := s.now()
	s.mu.Unlock()
	if w == nil {
		return false, time.Time{}
	}
	open, next := w.State(now)
	if open {
		return false, time.Time{}
	}
	if limit := now.Add(windowRecheck); next.IsZero() || next.After(limit) {
		next = limit
	}
	return true, next
}

// Wait returns once the campaign's window is open, or with the context's
// error.
func (s *SendWindows) Wait(ctx context.Context, campaignID string) error {
	for {
		closed, until := s.Closed(campaignID)
		if !closed {
			return nil
		}
		t := time.NewTimer(time.Until(until))
		select {
		case <-t.C:
		case <-ctx.Done():
			t.Stop()
			return ctx.Err()
		}
	}
}
