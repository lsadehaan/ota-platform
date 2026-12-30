package pipeline

import (
	"context"
	"fmt"
	"testing"
	"time"
)

// Every action for one message goes to one channel, in order, so the writer
// that has the create also gets the updates, a durable one included.
func TestLogProducerKeepsAMessageOnOneChannel(t *testing.T) {
	shards := make(MessageLogShards, 4)
	for i := range shards {
		shards[i] = make(chan MessageLogAction, 100)
	}
	p := NewLogProducer(shards, false)
	ctx := context.Background()
	for i := range 20 {
		id := fmt.Sprintf("msg-%d", i)
		_ = p.Publish(ctx, MessageLogAction{Action: "create", Log: &MessageLogEntry{ID: id}})
		_ = p.Publish(ctx, MessageLogAction{Action: "update", ID: id, Updates: map[string]interface{}{"status": "submitted"}})
	}
	// A durable update: answer it, and note the channel it came on.
	durableOn := make(chan int, 1)
	go func() {
		for {
			for i, ch := range shards {
				select {
				case a := <-ch:
					if a.Done != nil {
						durableOn <- i
						a.Done <- nil
						return
					}
					ch <- a
				default:
				}
			}
			time.Sleep(time.Millisecond)
		}
	}()
	dctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := p.PublishDurable(dctx, MessageLogAction{Action: "update", ID: "msg-7", Updates: map[string]interface{}{"status": "processed"}}); err != nil {
		t.Fatal(err)
	}
	durable := <-durableOn

	seen := map[string]int{} // message id -> channel
	used := map[int]bool{}
	for i, ch := range shards {
		for len(ch) > 0 {
			a := <-ch
			id := a.messageID()
			if prev, ok := seen[id]; ok && prev != i {
				t.Fatalf("%s on channels %d and %d", id, prev, i)
			}
			seen[id] = i
			used[i] = true
		}
	}
	if seen["msg-7"] != durable {
		t.Fatalf("msg-7 on channel %d, its durable update on %d", seen["msg-7"], durable)
	}
	if len(seen) != 20 {
		t.Fatalf("%d messages seen, want 20", len(seen))
	}
	if len(used) < 2 {
		t.Fatalf("20 messages on %d channel(s): not spread", len(used))
	}
}
