package scp81

import (
	"bytes"
	"encoding/hex"
	"net/netip"
	"strings"
	"testing"
)

func hx(t testing.TB, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(strings.NewReplacer(" ", "", "\n", "", "\t", "").Replace(s))
	if err != nil {
		t.Fatalf("bad hex %q: %v", s, err)
	}
	return b
}

// sgp11Connection is the '84' content of SGP.11 v4.2.2 Annex E
// OPEN_SCP81_SESSION resolved with the Annex B constants.
func sgp11Connection(t *testing.T) *Connection {
	return &Connection{
		BearerType:        0x02,
		BearerParams:      hx(t, "000003000002"),
		BufferSize:        0x0578,
		NetworkAccessName: hx(t, "0947534D4165554943 43"),
		Transport:         TransportTCPClient,
		Port:              0x1F41,
		Address:           netip.MustParseAddr("127.0.0.1"),
	}
}

func TestTriggerSGP11Template(t *testing.T) {
	const eid = "89001012012341234012345678901224" // SGP.02 2.4.4.2 example EID
	agent := "//se-id/eid/" + eid + ";//aa-id/aid/A000000559/1010FFFFFFFF8900000100"
	tr := &Trigger{
		Connection: sgp11Connection(t),
		HTTP:       &HTTPPost{Host: "localhost", AgentID: agent, URI: "/gsma/adminagent"},
	}
	got, err := tr.Encode()
	if err != nil {
		t.Fatal(err)
	}
	conn := "84 25 3507 02000003000002 3902 0578 470A 0947534D4165554943 43 3C03 02 1F41 3E05 21 7F000001"
	http := "8A09" + hex.EncodeToString([]byte("localhost")) +
		"8B" + hex.EncodeToString([]byte{byte(len(agent))}) + hex.EncodeToString([]byte(agent)) +
		"8C10" + hex.EncodeToString([]byte("/gsma/adminagent"))
	httpTLV := "89" + hex.EncodeToString([]byte{byte(len(hx(t, http)))}) + http
	sd := conn + httpTLV
	sdLen := len(hx(t, sd))
	// 83 and 81 lengths need the long form once the agent ID is in.
	want := hx(t, "81 81"+hex.EncodeToString([]byte{byte(sdLen + 3)})+" 83 81"+hex.EncodeToString([]byte{byte(sdLen)})+sd)
	if !bytes.Equal(got, want) {
		t.Fatalf("trigger\n got %X\nwant %X", got, want)
	}
	if got[6] != 0x84 || got[7] != 0x25 {
		t.Fatalf("connection parameters not '84 25': % X", got[:8])
	}
	pt, err := ParseTrigger(got)
	if err != nil {
		t.Fatal(err)
	}
	if pt.HTTP.AgentID != agent || pt.HTTP.URI != "/gsma/adminagent" || !bytes.Equal(pt.RawConnection, hx(t, conn)[2:]) {
		t.Fatalf("parsed %+v", pt)
	}
}

func TestTriggerMNOAndRetryVariants(t *testing.T) {
	tr := &Trigger{
		Security: &Security{Identity: []byte("card0001"), KVN: 0x40, KID: 0x01},
		Retry:    &Retry{Counter: 2, Seconds: 1},
	}
	got, err := tr.Encode()
	if err != nil {
		t.Fatal(err)
	}
	want := hx(t, "81 19 83 17 85 0C 08 6361726430303031 02 40 01 86 07 0002 25 03 00 00 10")
	if !bytes.Equal(got, want) {
		t.Fatalf("got %X want %X", got, want)
	}
	// SGP.11's retry variant sends the Timer TLV with CR set ('A5').
	pt, err := ParseTrigger(hx(t, "81 0B 83 09 86 07 0002 A5 03 00 00 10"))
	if err != nil {
		t.Fatal(err)
	}
	if pt.Retry.Counter != 2 || pt.Retry.Seconds != 1 || pt.Retry.Hours != 0 {
		t.Fatalf("retry %+v", pt.Retry)
	}
	// Codex's vector: '25 03 10 32 54' is 01:23:45.
	pt, err = ParseTrigger(hx(t, "81 0B 83 09 86 07 0005 25 03 10 32 54"))
	if err != nil || pt.Retry.Hours != 1 || pt.Retry.Minutes != 23 || pt.Retry.Seconds != 45 {
		t.Fatalf("retry %+v %v", pt.Retry, err)
	}
	r, _ := (&Retry{Counter: 5, Hours: 1, Minutes: 23, Seconds: 45}).encode()
	if !bytes.Equal(r, hx(t, "0005 25 03 10 32 54")) {
		t.Fatalf("retry encode %X", r)
	}
}

// The 56-byte example trigger of the background note (CR-set connection
// tags): every length checked by hand and by Codex.
func TestParseNoteTrigger(t *testing.T) {
	b := hx(t, `81 36 83 34
		84 13 B5 01 03 B9 02 04 00 BC 03 02 01 BB BE 05 21 C0 00 02 0A
		85 0C 08 63 61 72 64 30 30 30 31 02 40 01
		89 0F 8A 07 6F 74 61 2E 6C 61 62 8C 04 2F 72 61 73`)
	if len(b) != 56 {
		t.Fatalf("len %d", len(b))
	}
	pt, err := ParseTrigger(b)
	if err != nil {
		t.Fatal(err)
	}
	if string(pt.Security.Identity) != "card0001" || pt.Security.KVN != 0x40 || pt.Security.KID != 0x01 ||
		pt.HTTP.Host != "ota.lab" || pt.HTTP.URI != "/ras" || len(pt.RawConnection) != 0x13 {
		t.Fatalf("parsed %+v %+v", pt.Security, pt.HTTP)
	}
}

func TestEmptyTriggerUsesDefaults(t *testing.T) {
	got, err := (&Trigger{}).Encode()
	if err != nil || !bytes.Equal(got, []byte{0x81, 0x00}) {
		t.Fatalf("%X %v", got, err)
	}
	got, _ = (&Trigger{HTTP: &HTTPPost{}}).Encode()
	if !bytes.Equal(got, []byte{0x81, 0x00}) {
		t.Fatalf("empty HTTP parameters not omitted: %X", got)
	}
}

func TestParseTriggerRejects(t *testing.T) {
	for _, s := range []string{
		"", "81", "82 00", "81 01 83", "81 02 83 00 00",
		"81 06 83 04 85 02 01 41",               // identity length overruns
		"81 08 83 06 85 04 01 41 03 40",         // '02' missing
		"81 0A 83 08 8A 02 41 41 8A 02 41 41",   // unknown tag at SD level / duplicate
		"81 08 83 06 86 04 0001 2503",           // short retry
		"81 0B 83 09 86 07 0005 25 03 1A 00 00", // not semi-octets
	} {
		if _, err := ParseTrigger(hx(t, s)); err == nil {
			t.Errorf("ParseTrigger(%s) accepted", s)
		}
	}
}

func TestSGP02Identity(t *testing.T) {
	// SGP.02 v4.2 2.4.4.1 example: 45 bytes, 90 hex characters.
	const ex = "8001028110010203040506070809010203040506074F10000102030405060708090A0B0C0D0E0F820101830140"
	if len(ex) != 90 {
		t.Fatalf("example has %d characters", len(ex))
	}
	id, ok := ParseSGP02Identity([]byte(ex))
	if !ok || id.KID != 0x01 || id.KVN != 0x40 || len(id.SDAID) != 16 {
		t.Fatalf("parse: %+v %v", id, ok)
	}
	if id.String() != ex {
		t.Fatalf("String() = %s", id.String())
	}
	k1, f1 := LookupKey([]byte(ex))
	k2, f2 := LookupKey([]byte(strings.ToLower(ex)))
	if f1 != IdentityFormatSGP02 || f2 != IdentityFormatSGP02 || !bytes.Equal(k1, k2) {
		t.Fatal("hex case changed the SGP.02 lookup key")
	}
	k3, f3 := LookupKey([]byte("card0001"))
	k4, _ := LookupKey([]byte("CARD0001"))
	if f3 != IdentityFormatOpaque || bytes.Equal(k3, k4) {
		t.Fatal("opaque identities must match exactly")
	}
	for _, bad := range []string{ex[:88], ex + "00", "x" + ex[1:], strings.Replace(ex, "820101", "820201", 1)} {
		if _, ok := ParseSGP02Identity([]byte(bad)); ok {
			t.Errorf("accepted %s", bad)
		}
	}
	// The lab card: EID from lab.yaml, UICC ISD AID, keyset 40/01.
	eid, err := EIDFromDigits("89999010000000000000000000000999")
	if err != nil {
		t.Fatal(err)
	}
	lab := SGP02Identity{EID: eid, SDAID: hx(t, "A000000151000000"), KID: 0x01, KVN: 0x40}
	if s := lab.String(); s != "8001028110899990100000000000000000000009994F08A000000151000000820101830140" {
		t.Fatalf("lab identity %s", s)
	}
}

func TestAIDFormat(t *testing.T) {
	aid := hx(t, "A0000000871002FF33FF018900000100")
	s := FormatAID(aid)
	if s != "//aid/A000000087/1002FF33FF018900000100" {
		t.Fatal(s)
	}
	back, err := ParseAID(strings.ToLower(s))
	if err != nil || !bytes.Equal(back, aid) {
		t.Fatalf("%X %v", back, err)
	}
	if s := FormatAID(hx(t, "A000000151")); s != "//aid/A000000151/" {
		t.Fatal(s)
	}
	for _, bad := range []string{"aid/A000000151/", "//aid/A0000001/00", "//aid/A000000151/0", "//aid/A000000151"} {
		if _, err := ParseAID(bad); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
	if a := AgentID("89999010000000000000000000000999", hx(t, "A000000151000000")); a != "//se-id/eid/89999010000000000000000000000999;//aa-id/aid/A000000151/000000" {
		t.Fatal(a)
	}
}

func TestPush(t *testing.T) {
	c := &Connection{BearerType: BearerDefault, BufferSize: 1400, Transport: TransportTCPClient, Port: 443, Address: netip.MustParseAddr("192.0.2.10")}
	a, err := PushOpenChannelAPDU(c)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(a, hx(t, "80EC0101 13 350103 39020578 3C030201BB 3E0521C000020A")) {
		t.Fatalf("%X", a)
	}
	a, _ = PushCATTPAPDU(0x1234, 0, nil)
	if !bytes.Equal(a, hx(t, "80EC0102 05 3C03001234")) {
		t.Fatalf("%X", a)
	}
}

func TestEncodeAPN(t *testing.T) {
	b, err := EncodeAPN("GSMAeUICC")
	if err != nil || !bytes.Equal(b, hx(t, "0947534D4165554943 43")) {
		t.Fatalf("%X %v", b, err)
	}
	if _, err := EncodeAPN("a..b"); err == nil {
		t.Fatal("empty label accepted")
	}
}
