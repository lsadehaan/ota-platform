package scp81

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"net/netip"
	"os"
	"strings"
	"testing"

	"ota-platform/pkg/gsm0348"
)

// Golden G1 vectors (testdata/scp81/g1_trigger.json, built from the SGP.11
// templates and the lab values by an independent generator).

type g1Conn struct {
	Raw               string  `json:"raw"`
	BearerDescription string  `json:"bearer_description"`
	BufferSize        int     `json:"buffer_size"`
	NetworkAccessName *string `json:"network_access_name"`
	Transport         struct {
		Port int `json:"port"`
	} `json:"transport"`
	DataDestinationAddress *struct {
		Address string `json:"address"`
	} `json:"data_destination_address"`
}

type g1Decoded struct {
	ConnectionParameters *g1Conn `json:"connection_parameters"`
	SecurityParameters   *struct {
		PSKIdentity string `json:"psk_identity"`
		KVN         string `json:"kvn"`
		KID         string `json:"kid"`
	} `json:"security_parameters"`
	RetryPolicy *struct {
		RetryCounter        int     `json:"retry_counter"`
		RetryWaitingSeconds int     `json:"retry_waiting_delay_seconds"`
		RetryReportFailure  *string `json:"retry_report_failure"`
	} `json:"retry_policy"`
	HTTPPost *struct {
		AdminHost *string `json:"admin_host"`
		AgentID   *string `json:"agent_id"`
		AdminURI  *string `json:"admin_uri"`
	} `json:"http_post"`
}

type g1SCP80 struct {
	SPI           string `json:"spi"`
	TAR           string `json:"tar"`
	Counter       string `json:"counter"`
	KIcKey        string `json:"kic_key"`
	KIDKey        string `json:"kid_key"`
	CommandPacket string `json:"command_packet"`
}

type g1Vector struct {
	Name       string    `json:"name"`
	TriggerTLV string    `json:"trigger_tlv"`
	Decoded    g1Decoded `json:"decoded"`
	SCP80      *g1SCP80  `json:"scp80"`
}

type g1File struct {
	Lab struct {
		PSKIdentity string `json:"psk_identity"`
		AgentID     string `json:"agent_id"`
	} `json:"lab"`
	Vectors           []g1Vector `json:"vectors"`
	MissingFieldCases []g1Vector `json:"missing_field_cases"`
}

func loadG1(t *testing.T) *g1File {
	t.Helper()
	b, err := os.ReadFile("../../testdata/scp81/g1_trigger.json")
	if err != nil {
		t.Fatal(err)
	}
	var f g1File
	if err := json.Unmarshal(b, &f); err != nil {
		t.Fatal(err)
	}
	if len(f.Vectors) == 0 {
		t.Fatal("no G1 vectors")
	}
	return &f
}

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatalf("hex %q: %v", s, err)
	}
	return b
}

func strOr(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// TestG1ParseGolden: every golden trigger parses to the generator's decoding.
func TestG1ParseGolden(t *testing.T) {
	f := loadG1(t)
	for _, v := range append(append([]g1Vector{}, f.Vectors...), f.MissingFieldCases...) {
		t.Run(v.Name, func(t *testing.T) {
			p, err := ParseTrigger(unhex(t, v.TriggerTLV))
			if err != nil {
				t.Fatal(err)
			}
			d := v.Decoded
			if c := d.ConnectionParameters; c != nil {
				if got := strings.ToUpper(hex.EncodeToString(p.RawConnection)); got != c.Raw {
					t.Errorf("84 = %s, want %s", got, c.Raw)
				}
			} else if len(p.RawConnection) != 0 {
				t.Errorf("unexpected 84 %X", p.RawConnection)
			}
			if s := d.SecurityParameters; s != nil {
				if p.Security == nil || string(p.Security.Identity) != s.PSKIdentity ||
					hex.EncodeToString([]byte{p.Security.KVN, p.Security.KID}) != strings.ToLower(s.KVN+s.KID) {
					t.Errorf("85 = %+v, want %+v", p.Security, s)
				}
			} else if p.Security != nil {
				t.Errorf("unexpected 85 %+v", p.Security)
			}
			if r := d.RetryPolicy; r != nil {
				if p.Retry == nil || int(p.Retry.Counter) != r.RetryCounter ||
					p.Retry.Hours*3600+p.Retry.Minutes*60+p.Retry.Seconds != r.RetryWaitingSeconds ||
					strings.ToUpper(hex.EncodeToString(p.Retry.FailureReport)) != strOr(r.RetryReportFailure) {
					t.Errorf("86 = %+v, want %+v", p.Retry, r)
				}
			} else if p.Retry != nil {
				t.Errorf("unexpected 86 %+v", p.Retry)
			}
			if h := d.HTTPPost; h != nil {
				if p.HTTP == nil || p.HTTP.Host != strOr(h.AdminHost) || p.HTTP.AgentID != strOr(h.AgentID) || p.HTTP.URI != strOr(h.AdminURI) {
					t.Errorf("89 = %+v, want host %q agent %q uri %q", p.HTTP, strOr(h.AdminHost), strOr(h.AgentID), strOr(h.AdminURI))
				}
			} else if p.HTTP != nil {
				t.Errorf("unexpected 89 %+v", p.HTTP)
			}
		})
	}
}

// TestG1BuildLabTriggers: our builder produces the lab triggers byte for
// byte (Amendment B Table 3-3 order, CR bits clear), and the SCP80 command
// packet carrying the full lab trigger matches the golden packet.
func TestG1BuildLabTriggers(t *testing.T) {
	f := loadG1(t)
	built := 0
	for _, v := range f.Vectors {
		if !strings.HasPrefix(v.Name, "lab_trigger") {
			continue
		}
		t.Run(v.Name, func(t *testing.T) {
			d := v.Decoded
			c := d.ConnectionParameters
			bd := unhex(t, c.BearerDescription)
			tr := &Trigger{Connection: &Connection{BearerType: bd[0], BearerParams: bd[1:], BufferSize: uint16(c.BufferSize),
				Transport: TransportTCPClient, Port: uint16(c.Transport.Port), Address: netip.MustParseAddr(c.DataDestinationAddress.Address)}}
			if c.NetworkAccessName != nil {
				tr.Connection.NetworkAccessName = unhex(t, *c.NetworkAccessName)
			}
			if s := d.SecurityParameters; s != nil {
				tr.Security = &Security{Identity: []byte(s.PSKIdentity), KVN: unhex(t, s.KVN)[0], KID: unhex(t, s.KID)[0]}
				id, ok := ParseSGP02Identity([]byte(s.PSKIdentity))
				if !ok || id.String() != s.PSKIdentity {
					t.Errorf("lab identity %q is not re-encoded identically", s.PSKIdentity)
				}
			}
			if h := d.HTTPPost; h != nil {
				tr.HTTP = &HTTPPost{Host: strOr(h.AdminHost), AgentID: strOr(h.AgentID), URI: strOr(h.AdminURI)}
			}
			got, err := tr.Encode()
			if err != nil {
				t.Fatal(err)
			}
			if want := unhex(t, v.TriggerTLV); !bytes.Equal(got, want) {
				t.Fatalf("trigger\n got %X\nwant %X", got, want)
			}
			if s := v.SCP80; s != nil {
				spi := unhex(t, s.SPI)
				if !bytes.Equal(spi, []byte{0x16, 0x39}) {
					t.Fatalf("vector SPI %X: test expects 1639", spi)
				}
				sp := &gsm0348.SecurityProfile{CertMode: gsm0348.CertCC, Ciphered: true, CounterMode: gsm0348.CounterReplayCheck,
					PoRMode: gsm0348.PoRAlways, PoRCertMode: gsm0348.CertCC, PoRCiphered: true, PoRProtocol: gsm0348.PoRViaSubmit,
					KIcAlgo: gsm0348.AlgoAES, KIcKeysetID: 1, KIDAlgo: gsm0348.AlgoAES, KIDKeysetID: 1}
				in := &gsm0348.CommandPacketInput{CipheringKey: unhex(t, s.KIcKey), SigningKey: unhex(t, s.KIDKey), UserData: got}
				copy(in.TAR[:], unhex(t, s.TAR))
				copy(in.Counter[:], unhex(t, s.Counter))
				pkt, err := sp.BuildCommandPacket(in)
				if err != nil {
					t.Fatal(err)
				}
				if want := unhex(t, s.CommandPacket); !bytes.Equal(pkt, want) {
					t.Fatalf("SCP80 packet\n got %X\nwant %X", pkt, want)
				}
			}
			built++
		})
	}
	if built < 2 {
		t.Fatalf("built %d lab triggers, want at least 2", built)
	}
}
