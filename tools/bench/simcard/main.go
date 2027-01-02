// simcard is the network and the cards of the benchmark: an SMSC that accepts
// every SMS, and behind it one card per number. A card deciphers and checks
// the command, runs it only if its counter is higher than any before, keeps a
// record of what it ran, and answers with the PoR that the command asks for.
//
// The SMSC sends receipts and answers over any link that is bound, and again
// until the other side has acknowledged them. HTTP:
//
//	GET  /        counts since the start
//	GET  /ran     a line per card: number, then the last 4 bytes of each command it ran, in order
//	POST /outage?s=10  drops all links and refuses new ones for 10 s
package main

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/idnteq/go-smsc/smpp"
	"ota-platform/internal/transport"
)

// redeliver is how long the SMSC waits for an acknowledgement.
const redeliver = 30 * time.Second

type smsc struct {
	kic, kid     []byte
	delay        time.Duration
	lose         float64
	sameLink     bool
	cards        sync.Map // number -> *card
	seq          atomic.Uint32
	down         atomic.Bool
	mu           sync.Mutex
	links        []*link
	shut         map[string]bool // system_ids that may not bind
	received     atomic.Int64
	refused      atomic.Int64
	broken       atomic.Int64
	lost         atomic.Int64
	redelivered  atomic.Int64
	acknowledged atomic.Int64
	onTheWay     atomic.Int64 // SMS that have not reached their card
}

type link struct {
	conn    net.Conn
	system  string // system_id of the bind
	write   sync.Mutex
	mu      sync.Mutex
	waiting map[uint32]chan bool // deliver_sm without a response, by sequence number
}

func (l *link) send(p *smpp.PDU) error {
	l.write.Lock()
	defer l.write.Unlock()
	_, err := l.conn.Write(smpp.EncodePDU(p))
	return err
}

func main() {
	addr := flag.String("addr", "127.0.0.1:2775", "SMPP listen address")
	httpAddr := flag.String("http", "127.0.0.1:8090", "HTTP listen address")
	delay := flag.Duration("delay", 2*time.Second, "time from submit to receipt; up to as much again is added at random")
	kic := flag.String("kic", "404142434445464748494a4b4c4d4e4f", "KIc of every card (AES)")
	kid := flag.String("kid", "505152535455565758595a5b5c5d5e5f", "KID of every card (AES)")
	lose := flag.Float64("lose", 0, "share of SMS whose receipt and answer never come, half of them never reach the card")
	same := flag.Bool("same-link", false, "send receipts and answers over the link of the SMS while it is up")
	flag.Parse()

	s := &smsc{delay: *delay, lose: *lose, sameLink: *same}
	var err error
	if s.kic, err = hex.DecodeString(*kic); err != nil {
		log.Fatal("kic: ", err)
	}
	if s.kid, err = hex.DecodeString(*kid); err != nil {
		log.Fatal("kid: ", err)
	}
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		log.Fatal(err)
	}
	go s.accept(ln)
	http.HandleFunc("GET /{$}", s.counts)
	http.HandleFunc("GET /ran", s.ran)
	http.HandleFunc("POST /outage", s.outage)
	log.Fatal(http.ListenAndServe(*httpAddr, nil))
}

func (s *smsc) accept(ln net.Listener) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			log.Fatal(err)
		}
		if s.down.Load() {
			_ = conn.Close()
			continue
		}
		go s.serve(&link{conn: conn, waiting: map[uint32]chan bool{}})
	}
}

func (s *smsc) serve(l *link) {
	defer s.unbind(l)
	r := bufio.NewReader(l.conn)
	for {
		pdu, err := read(r)
		if err != nil {
			return
		}
		resp := &smpp.PDU{CommandID: pdu.CommandID | 0x80000000, SequenceNumber: pdu.SequenceNumber}
		switch pdu.CommandID {
		case smpp.CmdBindTransceiver:
			resp.Body = smpp.WriteCStringBytes("SIMCARD")
			id, _, _ := bytes.Cut(pdu.Body, []byte{0})
			l.system = string(id)
			// The answer first: nothing may come before it.
			if l.send(resp) != nil || !s.bind(l) {
				return
			}
			continue
		case smpp.CmdSubmitSM:
			id := strconv.FormatUint(rand.Uint64(), 16) // unique across restarts too
			resp.Body = load(smpp.WriteCStringBytes(id))
			_, number, _, ud := smpp.ParseDeliverSM(pdu.Body)
			s.received.Add(1)
			wait := s.delay + rand.N(s.delay+1)
			s.onTheWay.Add(1)
			time.AfterFunc(wait, func() { s.deliver(l, id, number, ud) })
		case smpp.CmdDeliverSMResp:
			l.mu.Lock()
			done := l.waiting[pdu.SequenceNumber]
			delete(l.waiting, pdu.SequenceNumber)
			l.mu.Unlock()
			if done != nil {
				done <- pdu.CommandStatus == smpp.StatusOK
			}
			continue
		case smpp.CmdEnquireLink:
			resp.Body = load(nil)
		case smpp.CmdUnbind:
			_ = l.send(resp)
			return
		default:
			resp.CommandID, resp.CommandStatus = smpp.CmdGenericNack, smpp.StatusInvCmdID
		}
		if l.send(resp) != nil {
			return
		}
	}
}

// load adds the congestion_state to the body of an answer: this SMSC is never
// full. An engine sends nothing to one that does not say so.
func load(body []byte) []byte {
	return smpp.AppendTLV(body, smpp.TagCongestionState, []byte{0})
}

func read(r io.Reader) (*smpp.PDU, error) {
	head := make([]byte, 16)
	if _, err := io.ReadFull(r, head); err != nil {
		return nil, err
	}
	n := binary.BigEndian.Uint32(head)
	if n < 16 || n > smpp.MaxPDULength {
		return nil, fmt.Errorf("PDU of %d bytes", n)
	}
	raw := append(head, make([]byte, n-16)...)
	if _, err := io.ReadFull(r, raw[16:]); err != nil {
		return nil, err
	}
	return smpp.DecodePDU(raw)
}

func (s *smsc) bind(l *link) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.down.Load() || s.shut[l.system] {
		return false
	}
	s.links = append(s.links, l)
	return true
}

func (s *smsc) unbind(l *link) {
	_ = l.conn.Close()
	s.mu.Lock()
	for i, x := range s.links {
		if x == l {
			s.links = append(s.links[:i], s.links[i+1:]...)
			break
		}
	}
	s.mu.Unlock()
	l.mu.Lock()
	defer l.mu.Unlock()
	for seq, done := range l.waiting {
		delete(l.waiting, seq)
		done <- false
	}
	l.waiting = nil
}

// deliver brings an SMS to its card and reports back.
func (s *smsc) deliver(from *link, id, number string, ud []byte) {
	lost := rand.Float64() < s.lose
	if lost && rand.IntN(2) == 0 {
		s.onTheWay.Add(-1)
		s.lost.Add(1)
		return
	}
	v, _ := s.cards.LoadOrStore(number, &card{})
	cmd, err := open(ud, s.kic, s.kid)
	rsc := byte(rscBadCC)
	if err == nil {
		rsc = v.(*card).run(cmd)
	}
	s.onTheWay.Add(-1)
	switch rsc {
	case rscBadCC:
		s.broken.Add(1)
		log.Printf("%s: %v", number, err)
	case rscCNTRLow:
		s.refused.Add(1)
	}
	if lost {
		s.lost.Add(1)
		return
	}
	var por []byte
	if err == nil {
		if por, err = answer(cmd, rsc, s.kic, s.kid); err != nil {
			log.Fatalf("%s: %v", number, err)
		}
	}
	now := time.Now().Format("0601021504")
	receipt := fmt.Sprintf("id:%s sub:001 dlvrd:001 submit date:%s done date:%s stat:DELIVRD err:000 text:", id, now, now)
	body := deliverSM(number, "357", 0x04, []byte(receipt))
	viaSubmit := por != nil && cmd.spi2&0x20 != 0
	if por != nil && !viaSubmit {
		// SMS-DELIVER-REPORT with TP-PID, TP-DCS and TP-UD.
		report := append([]byte{0x40, 0x07, 0x7f, 0xf6, byte(len(por))}, por...)
		body = smpp.AppendTLV(body, transport.TagDeliverReport, report)
	}
	s.push(from, body)
	if viaSubmit {
		s.push(from, deliverSM(number, "", 0x40, por))
	}
}

// push sends a deliver_sm until a link has acknowledged it.
func (s *smsc) push(from *link, body []byte) {
	for try := 0; ; try++ {
		if try > 0 {
			s.redelivered.Add(1)
			time.Sleep(time.Second)
		}
		l := s.pick(from)
		if l == nil {
			continue
		}
		seq, done := s.seq.Add(1), make(chan bool, 1)
		l.mu.Lock()
		if l.waiting == nil {
			l.mu.Unlock()
			continue // just closed
		}
		l.waiting[seq] = done
		l.mu.Unlock()
		if l.send(&smpp.PDU{CommandID: smpp.CmdDeliverSM, SequenceNumber: seq, Body: body}) != nil {
			_ = l.conn.Close()
		}
		t := time.NewTimer(redeliver)
		select {
		case ok := <-done:
			t.Stop()
			if ok {
				s.acknowledged.Add(1)
				return
			}
		case <-t.C:
			l.mu.Lock()
			delete(l.waiting, seq)
			l.mu.Unlock()
		}
	}
}

func (s *smsc) pick(from *link) *link {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.links) == 0 {
		return nil
	}
	if s.sameLink {
		for _, l := range s.links {
			if l == from {
				return l
			}
		}
	}
	return s.links[rand.IntN(len(s.links))]
}

func deliverSM(source, dest string, esmClass byte, text []byte) []byte {
	b := []byte{0, 1, 1} // service_type, source TON and NPI
	b = append(b, smpp.WriteCStringBytes(source)...)
	b = append(b, 1, 1)
	b = append(b, smpp.WriteCStringBytes(dest)...)
	// protocol_id, priority, two times, registered, replace, data_coding, default message
	b = append(b, esmClass, 0, 0, 0, 0, 0, 0, 0xf6, 0, byte(len(text)))
	return append(b, text...)
}

func (s *smsc) counts(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	links := len(s.links)
	s.mu.Unlock()
	_ = json.NewEncoder(w).Encode(map[string]int64{"received": s.received.Load(), "refused_low_counter": s.refused.Load(),
		"unreadable": s.broken.Load(), "on_the_way": s.onTheWay.Load(), "lost": s.lost.Load(), "acknowledged": s.acknowledged.Load(),
		"redelivered": s.redelivered.Load(), "links": int64(links)})
}

func (s *smsc) ran(w http.ResponseWriter, _ *http.Request) {
	out := bufio.NewWriter(w)
	s.cards.Range(func(k, v any) bool {
		c := v.(*card)
		c.mu.Lock()
		_, _ = fmt.Fprintf(out, "%s %s\n", k, strings.Join(c.ran, " "))
		c.mu.Unlock()
		return true
	})
	_ = out.Flush()
}

func (s *smsc) outage(w http.ResponseWriter, r *http.Request) {
	sec, err := strconv.Atoi(r.FormValue("s"))
	if err != nil {
		http.Error(w, "s: seconds", http.StatusBadRequest)
		return
	}
	// Of one engine, by its system_id, or of all.
	id := r.FormValue("system_id")
	allow := func(ok bool) {
		s.mu.Lock()
		defer s.mu.Unlock()
		if id == "" {
			s.down.Store(!ok)
			return
		}
		if s.shut == nil {
			s.shut = map[string]bool{}
		}
		s.shut[id] = !ok
	}
	allow(false)
	s.mu.Lock()
	links := append([]*link(nil), s.links...)
	s.mu.Unlock()
	for _, l := range links {
		if id == "" || l.system == id {
			_ = l.conn.Close()
		}
	}
	time.AfterFunc(time.Duration(sec)*time.Second, func() { allow(true) })
}
