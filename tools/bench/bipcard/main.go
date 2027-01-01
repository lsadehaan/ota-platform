// Command bipcard plays the BIP side of many cards: it gets the SCP81 triggers
// that the cards received by SMS, and for each opens a TCP connection to the
// address in the trigger, does a TLS 1.2 PSK handshake and runs the HTTP admin
// session, with code of its own, not the engine's. It notes what every card ran.
//
//	bipcard -psk <hex> -open 2s -never 10
//
// POST /trigger {"imsi": "...", "counter": 1, "data": "<hex>"} is a trigger with the
// counter of its SMS and its secured data. GET /stats says what
// happened since the start or the last POST /reset.
package main

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"hash/fnv"
	"log"
	"maps"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
)

type cards struct {
	psk     []byte
	open    time.Duration
	never   int
	timeout time.Duration

	mu       sync.Mutex
	last     map[string]uint64 // counter of the last trigger, by IMSI
	channels sync.Map          // one *sync.Mutex per IMSI
	*stats                     // of this run: sessions that began before a reset write to the old one
}

// stats is what happened since the last reset.
type stats struct {
	triggers, never, started, running, most int
	scripts, bytes                          int
	down, up                                int64
	errors                                  map[string]int
	ran                                     map[string]int // commands run, by IMSI
	connect, handshake, whole               []time.Duration
	begin, end                              time.Time
}

// neverConnects picks the cards without a data connection, always the same.
func (c *cards) neverConnects(imsi string) bool {
	h := fnv.New32a()
	_, _ = h.Write([]byte(imsi))
	return int(h.Sum32()%100) < c.never
}

// trigger starts a session. The same trigger comes again when the answer to the
// first one was lost: it is ignored.
func (c *cards) trigger(imsi string, counter uint64, t *trigger) {
	c.mu.Lock()
	if counter <= c.last[imsi] {
		c.mu.Unlock()
		return
	}
	c.last[imsi] = counter
	c.triggers++
	if c.begin.IsZero() {
		c.begin = time.Now()
		c.end = c.begin
	}
	if c.neverConnects(imsi) {
		c.stats.never++
		c.mu.Unlock()
		return
	}
	run := c.stats
	c.mu.Unlock()
	channel, _ := c.channels.LoadOrStore(imsi, new(sync.Mutex))
	go func() {
		// a card has one channel: a later trigger waits until the session is over
		channel.(*sync.Mutex).Lock()
		defer channel.(*sync.Mutex).Unlock()
		time.Sleep(c.open)
		c.mu.Lock()
		if c.stats != run { // reset: this one belongs to an earlier campaign
			c.mu.Unlock()
			return
		}
		run.started++
		run.running++
		run.most = max(run.most, run.running)
		c.mu.Unlock()
		start := time.Now()
		s := t.run(c.psk, c.timeout)
		whole := time.Since(start)
		c.mu.Lock()
		defer c.mu.Unlock()
		run.running--
		run.end = time.Now()
		run.scripts += s.scripts
		run.bytes += s.script
		run.down += s.down
		run.up += s.up
		if s.apdus > 0 {
			run.ran[imsi] += s.apdus
		}
		if s.err != nil {
			what := addresses.ReplaceAllString(s.err.Error(), "")
			if run.errors[what]++; run.errors[what] == 1 {
				log.Printf("card %s: %v", imsi, s.err)
			}
			return
		}
		run.connect = append(run.connect, s.connect)
		run.handshake = append(run.handshake, s.handshake)
		run.whole = append(run.whole, whole)
	}()
}

// addresses are left out of an error, so that equal ones are counted together.
var addresses = regexp.MustCompile(` tcp \S+->\S+:`)

func percentiles(d []time.Duration) map[string]float64 {
	if len(d) == 0 {
		return nil
	}
	d = slices.Clone(d)
	slices.Sort(d)
	at := func(p float64) float64 {
		return d[max(0, int(math.Ceil(p*float64(len(d))))-1)].Seconds()
	}
	return map[string]float64{"p50": at(.5), "p95": at(.95), "p99": at(.99), "max": at(1)}
}

func (c *cards) report() map[string]any {
	c.mu.Lock()
	defer c.mu.Unlock()
	commands, perCard := 0, map[int]int{}
	for _, n := range c.ran {
		commands += n
		perCard[n]++
	}
	return map[string]any{
		"triggers": c.triggers, "never_connect": c.stats.never, "sessions": c.started, "open": c.running, "most_open": c.most,
		"completed": len(c.whole), "errors": maps.Clone(c.errors), "cards_ran": len(c.ran), "scripts": c.scripts,
		"commands": commands, "command_bytes": c.bytes, "cards_by_commands": perCard,
		"tcp_bytes_down": c.down, "tcp_bytes_up": c.up,
		"connect_s": percentiles(c.connect), "handshake_s": percentiles(c.handshake), "session_s": percentiles(c.whole),
		"seconds": c.end.Sub(c.begin).Seconds(),
	}
}

func (c *cards) reset() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.stats = &stats{errors: map[string]int{}, ran: map[string]int{}}
}

func main() {
	listen := flag.String("listen", "127.0.0.1:9081", "address for triggers and statistics")
	psk := flag.String("psk", "", "PSK of all cards, hex")
	c := &cards{last: map[string]uint64{}}
	flag.DurationVar(&c.open, "open", 2*time.Second, "time from the trigger to the TCP connection: the phone opens the data channel")
	flag.IntVar(&c.never, "never", 0, "percentage of the cards that never connect")
	flag.DurationVar(&c.timeout, "timeout", 2*time.Minute, "a session that takes longer is given up")
	flag.Parse()
	var err error
	if c.psk, err = hex.DecodeString(*psk); err != nil || len(c.psk) < 16 {
		log.Fatal("-psk: at least 16 bytes of hex")
	}
	c.reset()
	log.Printf("listening on %s", *listen)
	log.Fatal(http.ListenAndServe(*listen, c.handler()))
}

func (c *cards) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /trigger", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			IMSI, Data string
			Counter    uint64
		}
		if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		b, err := hex.DecodeString(strings.TrimSpace(in.Data))
		var t *trigger
		if err == nil {
			t, err = parseTrigger(b)
		}
		if err == nil && in.Counter == 0 {
			err = errors.New("no counter")
		}
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		c.trigger(in.IMSI, in.Counter, t)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("GET /stats", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(c.report())
	})
	mux.HandleFunc("POST /reset", func(w http.ResponseWriter, _ *http.Request) {
		c.reset()
		w.WriteHeader(http.StatusNoContent)
	})
	return mux
}
