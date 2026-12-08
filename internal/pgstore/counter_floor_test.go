package pgstore

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"ota-platform/internal/testdb"
)

// With the unix_time floor, counters jump to at least the current time and
// then keep increasing; without it they continue from the stored value.
func TestCounterFloor(t *testing.T) {
	d := testdb.DB(t)
	ctx := context.Background()
	card, app := uuid.NewString(), uuid.NewString()
	t.Cleanup(func() {
		d.Exec(`DELETE FROM card_counters WHERE card_id = ?`, card)
		_ = SetCounterFloor("")
	})
	alloc := NewDBCounterAllocator(d)

	start, err := alloc(ctx, card, app, 1)
	if err != nil || start != 0 {
		t.Fatalf("first range: %d %v", start, err)
	}
	if err := SetCounterFloor("unix_time"); err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()
	start, err = alloc(ctx, card, app, 5)
	if err != nil || start < now {
		t.Fatalf("floored range starts at %d, want >= %d (%v)", start, now, err)
	}
	next, _ := alloc(ctx, card, app, 1)
	if next != start+5 {
		t.Fatalf("next %d, want %d", next, start+5)
	}
	if err := SetCounterFloor(""); err != nil {
		t.Fatal(err)
	}
	if again, _ := alloc(ctx, card, app, 1); again != next+1 {
		t.Fatalf("without floor %d, want %d", again, next+1)
	}
	if SetCounterFloor("bogus") == nil {
		t.Fatal("bogus mode accepted")
	}
}
