package transport_test

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"io"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/idnteq/go-smsc/smpp"
	"ota-platform/internal/db"
	"ota-platform/internal/execstate"
	"ota-platform/internal/executor"
	"ota-platform/internal/keystore"
	"ota-platform/internal/pipeline"
	"ota-platform/internal/transport"
)

// A slow SMSC must slow the engine down, never stop it for good.
//
// The SMSC here answers each submit_sm after a delay and then sends its
// receipt at once. The engine runs with tiny buffers, and every card shares
// one card-lock stripe, so the situation of a big campaign against a slow
// SMSC comes about in a few dozen cards:
//
//  1. an activate worker holds the card lock and waits for room in the full
//     SMS channel;
//  2. the gateway workers wait for submit_sm_resp;
//  3. receipts wait for the card lock, the receipt channel fills, go-smsc's
//     deliver queue fills and its read loop stops reading, also the
//     submit_sm_resp the gateway waits for.
//
// Before, nothing in that cycle had a timeout: the engine stopped for good.
func TestSlowSMSCDoesNotDeadlock(t *testing.T) {
	smsc := startSlowSMSC(t, 5*time.Millisecond)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	bus := pipeline.NewBus(pipeline.BusConfig{Events: 2, MessageLog: 1000, MessageWriters: 1, CardStates: 1000})
	go bus.FollowUps.Run(ctx)

	coord := newMemCoord()
	worker := executor.NewCardWorker(nil, coord, nil, time.Hour, memKeys{}, nil,
		pipeline.NewSMSProducer(bus.SendSMSCh, bus.Outbox), discard{}, bus.FollowUps, pipeline.NewThrottle(),
		memStates{}, &memCounters{n: map[string]int64{}}, nil, zap.NewNop())

	gw := transport.NewInProcessGateway(
		smpp.Config{Host: "127.0.0.1", Port: smsc.port, SystemID: "test", Password: "test", EnquireLinkSec: 30},
		smpp.PoolConfig{Connections: 1, WindowSize: 2, DeliverWorkers: 1, DeliverQueueSize: 1, SubmitTimeout: 3 * time.Second},
		bus, noMT{}, alone{}, noMSISDN{}, zap.NewNop())
	if err := gw.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = gw.Close() }()

	// The engine's worker pools, as cmd/ota-engine runs them.
	pool := func(n int, first, ch <-chan pipeline.CardEvent) {
		for range n {
			go func() {
				for {
					var ev pipeline.CardEvent
					select {
					case ev = <-first:
					case ev = <-ch:
					case <-ctx.Done():
						return
					}
					_ = worker.HandleCardEvent(context.WithoutCancel(ctx), &ev)
				}
			}()
		}
	}
	pool(4, bus.FollowUps.C(), bus.ActivateCh)
	pool(2, nil, bus.DLRCh)
	go func() {
		for {
			select {
			case msg := <-bus.SendSMSCh:
				_ = gw.HandleSendSMS(context.WithoutCancel(ctx), msg)
			case <-ctx.Done():
				return
			}
		}
	}()

	cards := sameStripeCards(150)
	go func() {
		for _, card := range cards {
			select {
			case bus.ActivateCh <- pipeline.CardEvent{Type: "card.activate", EventID: uuid.NewString(), CampaignID: "camp", CardID: card, Step: 1}:
			case <-ctx.Done():
				return
			}
		}
	}()

	deadline := time.Now().Add(20 * time.Second)
	for {
		waiting := coord.count("awaiting_por")
		if waiting == len(cards) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("after 20 s only %d of %d cards have their receipt (SMSC got %d submits); channels %v",
				waiting, len(cards), smsc.submits.Load(), bus.ChannelDepths())
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// sameStripeCards returns n card ids that share one card-lock stripe (FNV-1a
// modulo 4096, as the executor's lockCard).
func sameStripeCards(n int) []string {
	stripe := func(id string) uint32 {
		h := fnv.New32a()
		h.Write([]byte(id))
		return h.Sum32() % 4096
	}
	want := stripe("card-0")
	out := []string{"card-0"}
	for i := 1; len(out) < n; i++ {
		if id := "card-" + strconv.Itoa(i); stripe(id) == want {
			out = append(out, id)
		}
	}
	return out
}

// ---- slow SMSC ----

type slowSMSC struct {
	t       *testing.T
	mu      sync.Mutex
	ln      net.Listener
	conns   []net.Conn
	port    int
	delay   time.Duration
	submits atomic.Int64
	seq     atomic.Uint32
}

func startSlowSMSC(t *testing.T, delay time.Duration) *slowSMSC {
	t.Helper()
	s := &slowSMSC{t: t, delay: delay}
	s.start()
	t.Cleanup(s.stop)
	return s
}

// start listens, after stop on the same port again.
func (s *slowSMSC) start() {
	s.t.Helper()
	ln, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", s.port))
	if err != nil {
		s.t.Fatal(err)
	}
	s.mu.Lock()
	s.ln, s.port = ln, ln.Addr().(*net.TCPAddr).Port
	s.mu.Unlock()
	go func() {
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			s.mu.Lock()
			s.conns = append(s.conns, conn)
			s.mu.Unlock()
			go s.serve(conn)
		}
	}()
}

// stop drops all links and refuses new ones.
func (s *slowSMSC) stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	_ = s.ln.Close()
	for _, c := range s.conns {
		_ = c.Close()
	}
	s.conns = nil
}

func (s *slowSMSC) serve(conn net.Conn) {
	var wmu sync.Mutex
	write := func(p *smpp.PDU) {
		wmu.Lock()
		defer wmu.Unlock()
		_, _ = conn.Write(smpp.EncodePDU(p))
	}
	head := make([]byte, 16)
	for {
		if _, err := io.ReadFull(conn, head); err != nil {
			return
		}
		raw := make([]byte, binary.BigEndian.Uint32(head[0:4]))
		copy(raw, head)
		if _, err := io.ReadFull(conn, raw[16:]); err != nil {
			return
		}
		pdu, err := smpp.DecodePDU(raw)
		if err != nil {
			return
		}
		switch pdu.CommandID {
		case smpp.CmdBindTransceiver:
			write(&smpp.PDU{CommandID: smpp.CmdBindTransceiverResp, SequenceNumber: pdu.SequenceNumber, Body: []byte("SLOW\x00")})
		case smpp.CmdEnquireLink:
			write(&smpp.PDU{CommandID: smpp.CmdEnquireLinkResp, SequenceNumber: pdu.SequenceNumber})
		case smpp.CmdSubmitSM:
			n := s.submits.Add(1)
			id := fmt.Sprintf("S%d", n)
			go func(seq uint32) {
				time.Sleep(s.delay)
				write(&smpp.PDU{CommandID: smpp.CmdSubmitSMResp, SequenceNumber: seq, Body: append([]byte(id), 0)})
				receipt := fmt.Sprintf("id:%s sub:001 dlvrd:001 submit date:2612121200 done date:2612121200 stat:DELIVRD err:000 text:", id)
				write(&smpp.PDU{CommandID: smpp.CmdDeliverSM, SequenceNumber: s.seq.Add(1), Body: deliverBody(0x04, []byte(receipt))})
			}(pdu.SequenceNumber)
		}
	}
}

// deliverBody is a deliver_sm body with empty addresses.
func deliverBody(esmClass byte, sm []byte) []byte {
	b := []byte{0, 0, 0, 0, 1, 1, 0, esmClass, 0, 0, 0, 0, 0, 0, 0, 0, byte(len(sm))}
	return append(b, sm...)
}

// ---- engine fakes ----

type memCoord struct {
	mu     sync.Mutex
	states map[string]*execstate.CardState
}

func newMemCoord() *memCoord { return &memCoord{states: map[string]*execstate.CardState{}} }

func (c *memCoord) count(status string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, st := range c.states {
		if st.Status == status {
			n++
		}
	}
	return n
}

func (c *memCoord) GetCampaignStatus(context.Context, string) (string, error) { return "running", nil }
func (c *memCoord) SetCardState(_ context.Context, campaignID, cardID string, st *execstate.CardState) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	cp := *st
	c.states[campaignID+"/"+cardID] = &cp
	return nil
}
func (c *memCoord) GetCardState(_ context.Context, campaignID, cardID string) (*execstate.CardState, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if st, ok := c.states[campaignID+"/"+cardID]; ok {
		cp := *st
		return &cp, nil
	}
	return &execstate.CardState{CampaignID: campaignID, CurrentStep: 1, Status: "pending"}, nil
}
func (c *memCoord) GetCachedProfile(_ context.Context, _ string, out interface{}) error {
	b, _ := json.Marshal(db.Profile{Name: "slow", PID: 0x7f, DCS: 0xf6, BufferSize: 140, MaxConcatSMS: 1})
	return json.Unmarshal(b, out)
}
func (c *memCoord) CacheProfile(context.Context, string, interface{}) error { return nil }
func (c *memCoord) GetCachedCampaignParams(context.Context, string) (*execstate.CampaignParams, error) {
	return &execstate.CampaignParams{MaxRetries: 1}, nil
}
func (c *memCoord) CacheCampaignParams(context.Context, string, *execstate.CampaignParams) error {
	return nil
}
func (c *memCoord) GetCampaignCommands(context.Context, string) ([]execstate.CampaignCommandCache, error) {
	script, _ := hex.DecodeString("00a4000c026f7b00b000000c")
	return []execstate.CampaignCommandCache{{
		Sequence: 1, ApplicationID: "app", Script: script, ExpectResponse: true, TAR: []byte{0xb0, 0x00, 0x12},
		KIcAlgo: "AES", KIcMode: "AES_CBC", KIdAlgo: "AES", KIdMode: "AES_CMAC",
		CertMode: "CC", Ciphered: true, CounterMode: "COUNTER_MUST_BE_HIGHER",
		PORMode: "REPLY_ALWAYS", PORProtocol: "SMS_DELIVER_REPORT", PORCertMode: "NO_SECURITY",
	}}, nil
}
func (c *memCoord) CacheCampaignCommands(context.Context, string, []execstate.CampaignCommandCache) error {
	return nil
}
func (c *memCoord) EvictCardState(string, string) {}

type memKeys struct{}

func (memKeys) GetKeys(_ context.Context, cardID string) (*keystore.CardKeyMaterial, error) {
	// Placeholder test keys (not any real card's).
	k, _ := hex.DecodeString("000102030405060708090a0b0c0d0e0f")
	return &keystore.CardKeyMaterial{Keysets: map[byte]*keystore.SCP80Keyset{3: {KIc: k, KID: k}}, KVN: 3, ProfileID: "p1", MSISDN: "msisdn-" + cardID}, nil
}

type memCounters struct {
	mu sync.Mutex
	n  map[string]int64
}

func (c *memCounters) IncrCounter(_ context.Context, card, app string) (int64, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.n[card+app]++
	return c.n[card+app], nil
}
func (c *memCounters) EvictCard(string) {}

type memStates struct{}

func (memStates) WriteCardState(context.Context, pipeline.CardStateChange) error        { return nil }
func (memStates) WriteCardStateDurable(context.Context, pipeline.CardStateChange) error { return nil }

type discard struct{}

func (discard) Publish(context.Context, interface{}) error { return nil }
func (discard) PublishDurable(context.Context, pipeline.MessageEvent) error {
	return nil
}
func (discard) Close() error { return nil }

// alone is an engine without others.
type alone struct{}

func (alone) Alone() bool                                         { return true }
func (alone) Mine(string) bool                                    { return true }
func (alone) PassOn(context.Context, string, *smpp.Deliver) error { return nil }

func (alone) Wanted(context.Context, transport.MessageRef) bool { return true }
func (alone) Holds(context.Context, string) (bool, error)       { return false, nil }
func (alone) Enter(string) (func(), bool)                       { return func() {}, true }
func (alone) Offer(context.Context, *smpp.Deliver) bool         { return false }

type noMT struct{}

func (noMT) FindMT(context.Context, string) (*execstate.SMPPMapping, error) { return nil, nil }
func (noMT) PartReceipts(context.Context, string) ([]execstate.PartReceipt, error) {
	return nil, nil
}
func (noMT) Outstanding(context.Context, string) ([]string, error) { return nil, nil }
func (noMT) GetCampaignStatus(context.Context, string) (string, error) {
	return "running", nil
}
func (noMT) ActiveCampaign(context.Context, string) (string, error) { return "", nil }

type noMSISDN struct{}

func (noMSISDN) LookupCardByMSISDN(context.Context, string) (string, error) { return "", nil }
