package main

import (
	"bytes"
	"encoding/hex"
	"testing"

	"ota-platform/pkg/gsm0348"
)

// TestCard has the engine's packet code talk to the card.
func TestCard(t *testing.T) {
	kic, _ := hex.DecodeString("404142434445464748494a4b4c4d4e4f")
	kid, _ := hex.DecodeString("505152535455565758595a5b5c5d5e5f")
	for _, por := range []struct {
		name     string
		cert     gsm0348.CertificationMode
		ciphered bool
	}{{"plain", gsm0348.CertNone, false}, {"signed", gsm0348.CertCC, false}, {"signed and ciphered", gsm0348.CertCC, true}} {
		t.Run(por.name, func(t *testing.T) {
			sp := &gsm0348.SecurityProfile{CertMode: gsm0348.CertCC, Ciphered: true, CounterMode: gsm0348.CounterReplayCheck,
				PoRMode: gsm0348.PoRAlways, PoRCertMode: por.cert, PoRCiphered: por.ciphered,
				KIcAlgo: gsm0348.AlgoAES, KIDAlgo: gsm0348.AlgoAES, KIcKeysetID: 1, KIDKeysetID: 1}
			c := &card{}
			send := func(counter byte, script []byte) byte {
				t.Helper()
				in := &gsm0348.CommandPacketInput{TAR: [3]byte{0xb0, 0, 1}, Counter: [5]byte{4: counter}, CipheringKey: kic, SigningKey: kid, UserData: script}
				pkt, err := sp.BuildCommandPacket(in)
				if err != nil {
					t.Fatal(err)
				}
				cmd, err := open(append([]byte{2, 0x70, 0}, pkt...), kic, kid)
				if err != nil {
					t.Fatal(err)
				}
				if !bytes.Equal(cmd.data, script) {
					t.Fatalf("the card reads %x, want %x", cmd.data, script)
				}
				ud, err := answer(cmd, c.run(cmd), kic, kid)
				if err != nil {
					t.Fatal(err)
				}
				resp, err := sp.ParseResponsePacket(ud, kic, kid)
				if err != nil {
					t.Fatal(err)
				}
				if resp.Counter != in.Counter || resp.TAR != in.TAR {
					t.Fatalf("answer for counter %x and TAR %x", resp.Counter, resp.TAR)
				}
				if resp.StatusCode == rscOK && (resp.Remote == nil || !resp.Remote.Success()) {
					t.Fatalf("no success in the answer: %+v", resp)
				}
				return resp.StatusCode
			}
			a := append(bytes.Clone(benchCommand), 0xaa, 0, 0, 1)
			b := append(bytes.Clone(a), a...) // two commands in one packet
			for i, want := range []struct {
				counter byte
				script  []byte
				rsc     byte
			}{{5, a, rscOK}, {5, a, rscCNTRLow}, {4, b, rscCNTRLow}, {9, b, rscOK}} {
				if got := send(want.counter, want.script); got != want.rsc {
					t.Errorf("command %d: status %02x, want %02x", i, got, want.rsc)
				}
			}
			if got := c.ran; len(got) != 2 || got[0] != "aa000001" || got[1] != "?"+hex.EncodeToString(b) {
				t.Errorf("the card ran %v", got)
			}
		})
	}
	if _, err := open(append([]byte{2, 0x70, 0}, make([]byte, 40)...), kic, kid); err == nil {
		t.Error("the card accepts a packet without security")
	}
}

func TestCMAC(t *testing.T) { // RFC 4493, examples 2 and 3
	key, _ := hex.DecodeString("2b7e151628aed2a6abf7158809cf4f3c")
	msg, _ := hex.DecodeString("6bc1bee22e409f96e93d7e117393172aae2d8a571e03ac9c9eb76fac45af8e5130c81c46a35ce411")
	for n, want := range map[int]string{16: "070a16b46b4d4144f79bdd9dd04a287c", 40: "dfa66747de9ae63030ca32611497c827"} {
		if got, err := cmac(key, msg[:n]); err != nil || hex.EncodeToString(got) != want {
			t.Errorf("CMAC of %d bytes = %x (%v), want %s", n, got, err, want)
		}
	}
}
