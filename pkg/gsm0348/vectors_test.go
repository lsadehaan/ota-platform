package gsm0348

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"testing"

	"ota-platform/pkg/smsframe"
)

// testdata/vectors.json comes from tools/gen_gsm0348_vectors.py: the
// expected values are computed by pySim (osmocom), never by this package.
// Its "reference" block records the pySim commit. All keys are test keys.

type vectorSPI struct {
	Counter            string `json:"counter"`
	Ciphering          bool   `json:"ciphering"`
	RCCCDS             string `json:"rc_cc_ds"`
	PoRInSubmit        bool   `json:"por_in_submit"`
	PoRShallBeCiphered bool   `json:"por_shall_be_ciphered"`
	PoRRCCCDS          string `json:"por_rc_cc_ds"`
	PoR                string `json:"por"`
}

type vectorKey struct {
	Algo   string `json:"algo"`
	Keyset byte   `json:"keyset"`
	Key    string `json:"key"`
}

type commandVector struct {
	Name     string    `json:"name"`
	SPI      vectorSPI `json:"spi"`
	KIc      vectorKey `json:"kic"`
	KID      vectorKey `json:"kid"`
	TAR      string    `json:"tar"`
	Counter  string    `json:"counter"`
	UserData string    `json:"userData"`
	Expected string    `json:"expected"`
}

type responseVector struct {
	Name          string    `json:"name"`
	SPI           vectorSPI `json:"spi"`
	KIc           vectorKey `json:"kic"`
	KID           vectorKey `json:"kid"`
	Transport     string    `json:"transport"`
	UD            string    `json:"ud"`
	DeliverReport *struct {
		TPDU    string `json:"tpdu"`
		RPError bool   `json:"rpError"`
	} `json:"deliverReport"`
	Expect struct {
		OK            bool   `json:"ok"`
		Why           string `json:"why"`
		TAR           string `json:"tar"`
		Counter       string `json:"counter"`
		Status        byte   `json:"status"`
		Data          string `json:"data"`
		Authenticated bool   `json:"authenticated"`
		Remote        *struct {
			Executed int    `json:"executed"`
			LastSW   string `json:"lastSW"`
			LastData string `json:"lastData"`
		} `json:"remote"`
	} `json:"expect"`
}

type vectorFile struct {
	Generator struct {
		Script string `json:"script"`
		SHA256 string `json:"sha256"`
	} `json:"generator"`
	Reference struct {
		Name   string `json:"name"`
		Commit string `json:"commit"`
	} `json:"reference"`
	CommandPackets  []commandVector  `json:"commandPackets"`
	ResponsePackets []responseVector `json:"responsePackets"`
}

func loadVectors(t testing.TB) *vectorFile {
	t.Helper()
	data, err := os.ReadFile("testdata/vectors.json")
	if err != nil {
		t.Fatalf("read vectors: %v", err)
	}
	var vf vectorFile
	if err := json.Unmarshal(data, &vf); err != nil {
		t.Fatalf("parse vectors: %v", err)
	}
	if vf.Reference.Name != "pySim" || len(vf.Reference.Commit) != 40 {
		t.Fatalf("vectors without a pinned reference: %+v", vf.Reference)
	}
	// The vectors must come from the generator as checked in: change the
	// script, regenerate (docs/testing/README.md).
	script, err := os.ReadFile("../../" + vf.Generator.Script)
	if err != nil {
		t.Fatalf("generator: %v", err)
	}
	if sum := sha256.Sum256(script); hex.EncodeToString(sum[:]) != vf.Generator.SHA256 {
		t.Fatalf("%s changed since testdata/vectors.json was generated; regenerate it", vf.Generator.Script)
	}
	if len(vf.CommandPackets) < 100 || len(vf.ResponsePackets) < 100 {
		t.Fatalf("vector file shrank: %d command, %d response packets", len(vf.CommandPackets), len(vf.ResponsePackets))
	}
	return &vf
}

// profileFromVector maps pySim's names (pySim/ota.py) to a profile.
func profileFromVector(t testing.TB, s vectorSPI, kic, kid vectorKey) *SecurityProfile {
	t.Helper()
	cert := func(v string) CertificationMode {
		switch v {
		case "no_rc_cc_ds":
			return CertNone
		case "rc":
			return CertRC
		case "cc":
			return CertCC
		}
		t.Fatalf("rc_cc_ds %q", v)
		return 0
	}
	sp := &SecurityProfile{
		CertMode:    cert(s.RCCCDS),
		Ciphered:    s.Ciphering,
		PoRCertMode: cert(s.PoRRCCCDS),
		PoRCiphered: s.PoRShallBeCiphered,
		PoRProtocol: PoRViaDeliverReport,
		KIcKeysetID: kic.Keyset,
		KIDKeysetID: kid.Keyset,
	}
	if s.PoRInSubmit {
		sp.PoRProtocol = PoRViaSubmit
	}
	switch s.Counter {
	case "no_counter":
		sp.CounterMode = CounterNone
	case "counter_no_replay_or_seq":
		sp.CounterMode = CounterNoReplay
	case "counter_must_be_higher":
		sp.CounterMode = CounterReplayCheck
	case "counter_must_be_lower": // pySim's name for b5b4=11, "one higher" in TS 102 225 5.1.1
		sp.CounterMode = CounterStrict
	default:
		t.Fatalf("counter %q", s.Counter)
	}
	switch s.PoR {
	case "no_por":
		sp.PoRMode = PoRNone
	case "por_required":
		sp.PoRMode = PoRAlways
	case "por_only_when_error":
		sp.PoRMode = PoROnError
	default:
		t.Fatalf("por %q", s.PoR)
	}
	algo := func(name string) (byte, CipherMode) {
		switch name {
		case "implicit", "crc32": // unused KIc/KID, or the RC (KID coded by the builder)
			return AlgoImplicit, 0
		case "single_des":
			return AlgoDES, CipherDES_CBC
		case "triple_des_cbc2":
			return AlgoDES, Cipher3DES_CBC_2Keys
		case "triple_des_cbc3":
			return AlgoDES, Cipher3DES_CBC_3Keys
		case "aes_cbc", "aes_cmac":
			return AlgoAES, CipherAES_CBC
		}
		t.Fatalf("algorithm %q", name)
		return 0, 0
	}
	sp.KIcAlgo, sp.KIcMode = algo(kic.Algo)
	sp.KIDAlgo, sp.KIDMode = algo(kid.Algo)
	return sp
}

func TestCommandPacketVectors(t *testing.T) {
	vf := loadVectors(t)
	for _, v := range vf.CommandPackets {
		t.Run(v.Name, func(t *testing.T) {
			sp := profileFromVector(t, v.SPI, v.KIc, v.KID)
			in := &CommandPacketInput{
				CipheringKey: mustDecodeHex(t, v.KIc.Key),
				SigningKey:   mustDecodeHex(t, v.KID.Key),
				UserData:     mustDecodeHex(t, v.UserData),
			}
			copy(in.TAR[:], mustDecodeHex(t, v.TAR))
			copy(in.Counter[:], mustDecodeHex(t, v.Counter))
			got, err := sp.BuildCommandPacket(in)
			if err != nil {
				t.Fatalf("BuildCommandPacket: %v", err)
			}
			if g := hex.EncodeToString(got); g != v.Expected {
				t.Errorf("packet differs from pySim\n  got:  %s\n  want: %s", g, v.Expected)
			}
		})
	}
}

func TestResponsePacketVectors(t *testing.T) {
	vf := loadVectors(t)
	for _, v := range vf.ResponsePackets {
		t.Run(v.Name, func(t *testing.T) {
			sp := profileFromVector(t, v.SPI, v.KIc, v.KID)
			ud := mustDecodeHex(t, v.UD)
			if dr := v.DeliverReport; dr != nil {
				// The PoR as the handset returns it (TS 23.040 9.2.2.1a).
				rep, err := smsframe.ParseDeliverReport(mustDecodeHex(t, dr.TPDU), dr.RPError)
				if err != nil {
					t.Fatalf("ParseDeliverReport: %v", err)
				}
				if !bytes.Equal(rep.UD, ud) {
					t.Fatalf("TP-UD %x, want %x", rep.UD, ud)
				}
				// Recognised as a response packet with or without TP-UDHI (TS 31.115 4.1).
				if udh, _ := SplitResponseUD(rep.UD); udh == nil {
					t.Fatal("no response packet header in the TP-UD")
				}
			}
			r, err := sp.ParseResponsePacket(ud, mustDecodeHex(t, v.KIc.Key), mustDecodeHex(t, v.KID.Key))
			want := v.Expect
			if !want.OK {
				if err == nil {
					t.Fatalf("accepted (%s): status %02X authenticated=%v", want.Why, r.StatusCode, r.Authenticated)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseResponsePacket: %v", err)
			}
			if hex.EncodeToString(r.TAR[:]) != want.TAR || hex.EncodeToString(r.Counter[:]) != want.Counter ||
				r.StatusCode != want.Status || hex.EncodeToString(r.Data) != want.Data {
				t.Errorf("got TAR %x CNTR %x status %02X data %x, want %s %s %02X %s",
					r.TAR, r.Counter, r.StatusCode, r.Data, want.TAR, want.Counter, want.Status, want.Data)
			}
			if r.Authenticated != want.Authenticated {
				t.Errorf("authenticated=%v, want %v", r.Authenticated, want.Authenticated)
			}
			switch {
			case want.Remote == nil && r.Remote != nil:
				t.Errorf("unexpected remote response %+v", r.Remote)
			case want.Remote != nil && r.Remote == nil:
				t.Errorf("no remote response, want %+v", want.Remote)
			case want.Remote != nil:
				if r.Remote.Executed != want.Remote.Executed || hex.EncodeToString([]byte{byte(r.Remote.LastSW >> 8), byte(r.Remote.LastSW)}) != want.Remote.LastSW ||
					hex.EncodeToString(r.Remote.LastData) != want.Remote.LastData {
					t.Errorf("remote %+v, want %+v", r.Remote, want.Remote)
				}
			}
		})
	}
}
