package controlplane_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"go.uber.org/zap"

	"ota-platform/internal/controlplane"
)

// A console client that subscribes and unsubscribes while the executor
// broadcasts card events must not race on the client's topic set. Before the
// fix this was a concurrent map read and write: -race reports it, and without
// -race the runtime can abort the whole engine.
func TestWebSocketSubscribeDuringBroadcast(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	hub := controlplane.NewWSHub(zap.NewNop())
	go hub.Run(ctx)

	srv := httptest.NewServer(http.HandlerFunc(hub.HandleWebSocket))
	defer srv.Close()

	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = conn.Close() }()

	// The client keeps one subscription, so the broadcasts below (to another
	// campaign) only read its topic set and send it nothing: a flood of
	// events would fill its buffer and the hub would drop it as slow.
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"action":"subscribe","topic":"campaign:watched"}`)); err != nil {
		t.Fatalf("write: %v", err)
	}
	time.Sleep(100 * time.Millisecond)

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		ev := &controlplane.WSEvent{Type: "card_status", CampaignID: "other"}
		for {
			select {
			case <-stop:
				return
			default:
				hub.BroadcastToCampaign("other", ev)
			}
		}
	}()

	for i := range 500 {
		action := "subscribe"
		if i%2 == 1 {
			action = "unsubscribe"
		}
		msg := fmt.Sprintf(`{"action":%q,"topic":"campaign:c%d"}`, action, i%7)
		if err := conn.WriteMessage(websocket.TextMessage, []byte(msg)); err != nil {
			t.Fatalf("write: %v", err)
		}
	}
	// Give the server's read loop time to apply the last messages.
	time.Sleep(200 * time.Millisecond)
	close(stop)
	wg.Wait()
}
