package cluster

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"ota-platform/internal/config"
)

func node(key string) *Node { return New(Config{Key: strings.Repeat(key, 32)}, zap.NewNop()) }

func TestCall(t *testing.T) {
	ctx := context.Background()
	n := node("a")
	n.Handle("double", func(_ context.Context, in []byte) (any, error) {
		var i int
		if err := json.Unmarshal(in, &i); err != nil {
			return nil, err
		}
		switch i {
		case 0:
			return nil, fmt.Errorf("%w: zero", ErrRefused)
		case 1:
			return nil, errors.New("broken")
		}
		return 2 * i, nil
	})
	srv := httptest.NewServer(n.Handler())
	defer srv.Close()

	var got int
	if err := node("a").Call(ctx, srv.URL, "double", 21, &got); err != nil || got != 42 {
		t.Fatalf("got %d, %v", got, err)
	}
	if err := node("a").Call(ctx, srv.URL, "double", 0, nil); !errors.Is(err, ErrRefused) {
		t.Fatalf("refusal: %v", err)
	}
	if err := node("a").Call(ctx, srv.URL, "double", 1, nil); err == nil || errors.Is(err, ErrRefused) {
		t.Fatalf("failure: %v", err)
	}
	if err := node("a").Check(ctx, []Engine{{URL: srv.URL}}); err != nil {
		t.Fatal(err)
	}
	if err := node("b").Check(ctx, []Engine{{URL: srv.URL}}); err == nil || !strings.Contains(err.Error(), "OTA_CLUSTER_KEY") {
		t.Fatalf("other key: %v", err)
	}
}

// What was signed is the call, its time and its content.
func TestSignature(t *testing.T) {
	n := node("a")
	ran := 0
	n.Handle("x", func(context.Context, []byte) (any, error) { ran++; return nil, nil })
	n.Handle("y", func(context.Context, []byte) (any, error) { ran++; return nil, nil })
	for name, c := range map[string]struct {
		change func(r *http.Request)
		ok     bool
	}{
		"as signed":    {func(*http.Request) {}, true},
		"no signature": {func(r *http.Request) { r.Header.Del(headerSign) }, false},
		"other call":   {func(r *http.Request) { r.URL.Path = "/cluster/y" }, false},
		"other body":   {func(r *http.Request) { r.Body = http.NoBody }, false},
		"other time": {func(r *http.Request) {
			r.Header.Set(headerTime, strconv.FormatInt(time.Now().Unix()+1, 10))
		}, false},
		"old": {func(r *http.Request) {
			at := strconv.FormatInt(time.Now().Add(-2*maxAge).Unix(), 10)
			r.Header.Set(headerTime, at)
			r.Header.Set(headerSign, n.sign("/cluster/x", at, []byte(`"in"`)))
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			ran = 0
			r, err := node("a").Request(context.Background(), "http://x", "x", []byte(`"in"`))
			if err != nil {
				t.Fatal(err)
			}
			c.change(r)
			w := httptest.NewRecorder()
			n.Handler().ServeHTTP(w, r)
			if ok := w.Code < 300; ok != c.ok || (ran == 1) != c.ok {
				t.Fatalf("status %d, ran %d times", w.Code, ran)
			}
		})
	}
}

func TestConfig(t *testing.T) {
	key := strings.Repeat("k", 32)
	for _, c := range []struct {
		url, key string
		alone    bool
		err      string
	}{
		{"", "", true, ""},
		{"http://10.0.0.5:8081/", key, false, ""},
		{"", key, true, "OTA_CLUSTER_URL"},
		{"10.0.0.5:8081", key, false, "OTA_CLUSTER_URL"},
		{"http://10.0.0.5:8081", "short", false, "OTA_CLUSTER_KEY"},
	} {
		t.Setenv("OTA_CLUSTER_URL", c.url)
		t.Setenv("OTA_CLUSTER_KEY", c.key)
		e := &config.Env{}
		got := ConfigFromEnv(e)
		if err := e.Err(); (got == nil) != c.alone || (err == nil) != (c.err == "") || err != nil && !strings.Contains(err.Error(), c.err) {
			t.Errorf("%+v: %+v, %v", c, got, err)
		}
		if err := e.Err(); err != nil && bytes.Contains([]byte(err.Error()), []byte(key)) {
			t.Error("the error shows the key")
		}
	}
}

type directory struct{ owner *Engine }

func (d directory) ID() uuid.UUID            { return uuid.Nil }
func (d directory) Engines() []Engine        { return []Engine{*d.owner} }
func (d directory) Mine(string) bool         { return false }
func (d directory) Elsewhere(string) *Engine { return d.owner }

// An engine that does not answer costs one message its time, not all.
func TestPassOnToAFrozenEngine(t *testing.T) {
	frozen := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-frozen }))
	defer srv.Close()
	defer close(frozen)
	p := NewPeers(&Config{Key: strings.Repeat("a", 32)}, directory{&Engine{Name: "x", URL: srv.URL}}, zap.NewNop())
	start := time.Now()
	for range 20 {
		if err := p.PassOn(context.Background(), "card", "deliver", nil); !errors.Is(err, ErrUnreachable) {
			t.Fatal(err)
		}
	}
	if d := time.Since(start); d > 2*passOnTimeout {
		t.Fatalf("20 messages took %v", d)
	}
}
