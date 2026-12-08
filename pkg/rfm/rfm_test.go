package rfm

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

// params decodes a JSON object the way the REST API does.
func params(t *testing.T, js string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(js), &m); err != nil {
		t.Fatalf("bad test JSON %s: %v", js, err)
	}
	return m
}

func TestEncodePLMN(t *testing.T) {
	// TS 24.008 10.5.1.3: octet 1 = MCC2 MCC1, octet 2 = MNC3 MCC3,
	// octet 3 = MNC2 MNC1 (high nibble first), MNC3 = F for a 2-digit MNC.
	cases := []struct{ in, want string }{
		{"00102", "00f120"},   // MCC 001, MNC 02: 0|0, F|1, 2|0
		{"00101", "00f110"},   // as the lab's ota_rfm.sh writes 001-01
		{"310410", "130014"},  // MCC 310, MNC 410: 1|3, 0|0, 1|4
		{"001-020", "000120"}, // 3-digit MNC 020: 0|0, 0|1, 2|0
		{"262 01", "62f210"},  // MCC 262, MNC 01: 6|2, F|2, 1|0
		{"234-15", "32f451"},  // MCC 234, MNC 15: 3|2, F|4, 5|1
	}
	for _, c := range cases {
		mcc, mnc, ok := parsePLMN(c.in)
		if !ok {
			t.Fatalf("parsePLMN(%q) failed", c.in)
		}
		if got := hex.EncodeToString(encodePLMN(mcc, mnc)); got != c.want {
			t.Errorf("%s: got %s, want %s", c.in, got, c.want)
		}
	}
}

func TestBuildScripts(t *testing.T) {
	cases := []struct {
		name, id, params string
		want             string // script hex
		apdus            []string
		summary          string
	}{
		{
			name: "fplmn one network", id: "rfm_update_fplmn", params: `{"plmns":["00102"]}`,
			// SELECT 6F7B: 00 A4 00 0C 02 6F7B
			// UPDATE BINARY offset 0, 12 bytes: 00 D6 00 00 0C | 00F120 + 3 x FFFFFF
			want:    "00a4000c026f7b" + "00d600000c" + "00f120" + strings.Repeat("ff", 9),
			apdus:   []string{"Select EF.FPLMN (6F7B)", "Write 12 bytes at offset 0"},
			summary: "Set the forbidden networks to 001-02.",
		},
		{
			name: "fplmn four networks, mixed forms", id: "rfm_update_fplmn",
			params:  `{"plmns":["00101","001-02","310 410","001-020"]}`,
			want:    "00a4000c026f7b" + "00d600000c" + "00f110" + "00f120" + "130014" + "000120",
			summary: "Set the forbidden networks to 001-01, 001-02, 310-410 and 001-020.",
		},
		{
			name: "fplmn as comma separated text", id: "rfm_update_fplmn", params: `{"plmns":"00101, 00102"}`,
			want:    "00a4000c026f7b" + "00d600000c" + "00f110" + "00f120" + strings.Repeat("ff", 6),
			summary: "Set the forbidden networks to 001-01 and 001-02.",
		},
		{
			name: "spn default display setting", id: "rfm_update_spn", params: `{"name":"Lab Net"}`,
			// SELECT 6F46; UPDATE BINARY offset 0, 17 bytes (0x11):
			// 01 | L=4C a=61 b=62 space=20 N=4E e=65 t=74 | 9 x FF
			want:    "00a4000c026f46" + "00d6000011" + "01" + "4c6162204e6574" + strings.Repeat("ff", 9),
			apdus:   []string{"Select EF.SPN (6F46)", "Write 17 bytes at offset 0"},
			summary: `Set the network name shown on the phone to "Lab Net" (display setting 1).`,
		},
		{
			name: "spn GSM characters outside ASCII", id: "rfm_update_spn",
			params: `{"name":"Café @home","display_condition":2}`,
			// 02 | C=43 a=61 f=66 é=05 space=20 @=00 h=68 o=6F m=6D e=65 | 6 x FF
			want: "00a4000c026f46" + "00d6000011" + "02" + "4361660520" + "00686f6d65" + strings.Repeat("ff", 6),
		},
		{
			name: "spn 16 chars, display setting as string", id: "rfm_update_spn",
			params: `{"name":"ABCDEFGHIJKLMNOP","display_condition":"0"}`,
			want:   "00a4000c026f46" + "00d6000011" + "00" + "4142434445464748494a4b4c4d4e4f50",
		},
		{
			name: "update file at offset", id: "rfm_update_file", params: `{"fid":"6FAD","offset":1,"data":"00 08"}`,
			// SELECT 6FAD; UPDATE BINARY P1P2 = 0001, Lc 02, data 0008
			want:    "00a4000c026fad" + "00d6000102" + "0008",
			apdus:   []string{"Select EF.AD (6FAD)", "Write 2 bytes at offset 1"},
			summary: "Write 2 bytes (0008) to EF.AD at offset 1.",
		},
		{
			name: "update file, offset as string, fills the file", id: "rfm_update_file",
			params: `{"fid":"6f78","offset":"1","data":"FF"}`,
			want:   "00a4000c026f78" + "00d6000101" + "ff",
		},
		{
			name: "read file default length", id: "rfm_read_file", params: `{"fid":"6f7b"}`,
			// SELECT 6F7B; READ BINARY offset 0, Le 0C (whole 12-byte file)
			want:    "00a4000c026f7b" + "00b000000c",
			apdus:   []string{"Select EF.FPLMN (6F7B)", "Read 12 bytes from offset 0"},
			summary: "Read 12 bytes of EF.FPLMN from offset 0.",
		},
		{
			name: "read file from offset to end", id: "rfm_read_file", params: `{"fid":"6f7b","offset":4,"length":null}`,
			want: "00a4000c026f7b" + "00b0000408", // 12 - 4 = 8 bytes
		},
		{
			name: "read IMSI, float offset and string length", id: "rfm_read_file",
			params: `{"fid":"6F07","offset":2.0,"length":"3"}`,
			want:   "00a4000c026f07" + "00b0000203",
		},
		{
			name: "read with empty optional fields", id: "rfm_read_file", params: `{"fid":"6f31","offset":"","length":""}`,
			want: "00a4000c026f31" + "00b0000001",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			b, err := BuildScript(c.id, params(t, c.params))
			if err != nil {
				t.Fatalf("BuildScript: %v", err)
			}
			if b.ScriptHex != c.want {
				t.Errorf("script\n got %s\nwant %s", b.ScriptHex, c.want)
			}
			if hex.EncodeToString(b.Script) != b.ScriptHex {
				t.Errorf("Script and ScriptHex differ")
			}
			var joined string
			for _, a := range b.APDUs {
				joined += a.Hex
			}
			if joined != b.ScriptHex {
				t.Errorf("APDUs %s do not add up to the script", joined)
			}
			if len(b.APDUs) != 2 {
				t.Errorf("got %d APDUs, want 2", len(b.APDUs))
			}
			for i, d := range c.apdus {
				if b.APDUs[i].Description != d {
					t.Errorf("APDU %d description %q, want %q", i, b.APDUs[i].Description, d)
				}
			}
			if c.summary != "" && b.Summary != c.summary {
				t.Errorf("summary %q, want %q", b.Summary, c.summary)
			}
			if b.TemplateID != c.id || !b.ExpectResponse {
				t.Errorf("template_id %q expect_response %v", b.TemplateID, b.ExpectResponse)
			}
		})
	}
}

func TestParamErrors(t *testing.T) {
	cases := []struct{ id, params, param string }{
		// forbidden networks
		{"rfm_update_fplmn", `{}`, "plmns"},
		{"rfm_update_fplmn", `{"plmns":null}`, "plmns"},
		{"rfm_update_fplmn", `{"plmns":[]}`, "plmns"},
		{"rfm_update_fplmn", `{"plmns":""}`, "plmns"},
		{"rfm_update_fplmn", `{"plmns":["00101","00102","00103","00104","00105"]}`, "plmns"},
		{"rfm_update_fplmn", `{"plmns":["00102","001-02"]}`, "plmns"}, // duplicate
		{"rfm_update_fplmn", `{"plmns":["0010"]}`, "plmns"},
		{"rfm_update_fplmn", `{"plmns":["0010203"]}`, "plmns"},
		{"rfm_update_fplmn", `{"plmns":["00a02"]}`, "plmns"},
		{"rfm_update_fplmn", `{"plmns":["001-2"]}`, "plmns"},
		{"rfm_update_fplmn", `{"plmns":["01-002"]}`, "plmns"},
		{"rfm_update_fplmn", `{"plmns":["001-02-3"]}`, "plmns"},
		{"rfm_update_fplmn", `{"plmns":[102]}`, "plmns"},
		{"rfm_update_fplmn", `{"plmns":102}`, "plmns"},
		{"rfm_update_fplmn", `{"plmns":["00102"],"extra":1}`, "extra"},
		// network name
		{"rfm_update_spn", `{}`, "name"},
		{"rfm_update_spn", `{"name":""}`, "name"},
		{"rfm_update_spn", `{"name":12}`, "name"},
		{"rfm_update_spn", `{"name":"ABCDEFGHIJKLMNOPQ"}`, "name"}, // 17 characters
		{"rfm_update_spn", `{"name":"Net €"}`, "name"},             // euro: extension table
		{"rfm_update_spn", `{"name":"Net [1]"}`, "name"},           // [ ]: extension table
		{"rfm_update_spn", `{"name":"网络"}`, "name"},
		{"rfm_update_spn", `{"name":"a\nb"}`, "name"},
		{"rfm_update_spn", `{"name":"Net","display_condition":256}`, "display_condition"},
		{"rfm_update_spn", `{"name":"Net","display_condition":-1}`, "display_condition"},
		{"rfm_update_spn", `{"name":"Net","display_condition":1.5}`, "display_condition"},
		{"rfm_update_spn", `{"name":"Net","display_condition":"one"}`, "display_condition"},
		{"rfm_update_spn", `{"name":"Net","display_condition":true}`, "display_condition"},
		// write bytes
		{"rfm_update_file", `{"data":"00"}`, "fid"},
		{"rfm_update_file", `{"fid":"6f7","data":"00"}`, "fid"},
		{"rfm_update_file", `{"fid":"zz7b","data":"00"}`, "fid"},
		{"rfm_update_file", `{"fid":"2fe2","data":"00"}`, "fid"}, // ICCID: not in ADF.USIM
		{"rfm_update_file", `{"fid":"6f42","data":"00"}`, "fid"}, // SMSP: linear fixed
		{"rfm_update_file", `{"fid":"6f07","data":"00"}`, "fid"}, // IMSI: read only
		{"rfm_update_file", `{"fid":6,"data":"00"}`, "fid"},
		{"rfm_update_file", `{"fid":"6f7b"}`, "data"},
		{"rfm_update_file", `{"fid":"6f7b","data":"abc"}`, "data"},
		{"rfm_update_file", `{"fid":"6f7b","data":"zz"}`, "data"},
		{"rfm_update_file", `{"fid":"6f7b","data":"` + strings.Repeat("00", 13) + `"}`, "data"}, // 13 > 12
		{"rfm_update_file", `{"fid":"6f7b","offset":11,"data":"0000"}`, "data"},
		{"rfm_update_file", `{"fid":"6f7b","offset":12,"data":"00"}`, "offset"},
		{"rfm_update_file", `{"fid":"6f7b","offset":-1,"data":"00"}`, "offset"},
		{"rfm_update_file", `{"fid":"6f7b","offset":0.5,"data":"00"}`, "offset"},
		{"rfm_update_file", `{"fid":"6f7b","offset":"x","data":"00"}`, "offset"},
		// read
		{"rfm_read_file", `{}`, "fid"},
		{"rfm_read_file", `{"fid":"2fe2"}`, "fid"},
		{"rfm_read_file", `{"fid":"6f7b","length":0}`, "length"},
		{"rfm_read_file", `{"fid":"6f7b","length":101}`, "length"},
		{"rfm_read_file", `{"fid":"6f7b","length":13}`, "length"},
		{"rfm_read_file", `{"fid":"6f7b","offset":4,"length":9}`, "length"},
		{"rfm_read_file", `{"fid":"6f7b","offset":12}`, "offset"},
		{"rfm_read_file", `{"fid":"6f7b","length":"2.5"}`, "length"},
	}
	for _, c := range cases {
		_, err := BuildScript(c.id, params(t, c.params))
		var pe *ParamError
		if !errors.As(err, &pe) {
			t.Errorf("%s %s: got %v, want a ParamError", c.id, c.params, err)
			continue
		}
		if pe.Param != c.param {
			t.Errorf("%s %s: error on %q (%v), want %q", c.id, c.params, pe.Param, err, c.param)
		}
		if pe.Msg == "" || !strings.HasSuffix(pe.Msg, ".") {
			t.Errorf("%s %s: message %q is not a sentence", c.id, c.params, pe.Msg)
		}
	}
}

func TestParamErrorText(t *testing.T) {
	_, err := BuildScript("rfm_update_fplmn", params(t, `{"plmns":["0010"]}`))
	want := `Forbidden networks: "0010" is not a network code. Use MCC + MNC, 5 or 6 digits, e.g. 00102 or 001-02.`
	if err == nil || err.Error() != want {
		t.Errorf("got %v\nwant %s", err, want)
	}
	_, err = BuildScript("rfm_update_spn", params(t, `{"name":"5 €"}`))
	if err == nil || !strings.HasPrefix(err.Error(), `Network name: The character "€" cannot be stored.`) {
		t.Errorf("got %v", err)
	}
}

func TestGoTypedParams(t *testing.T) {
	b, err := BuildScript("rfm_update_fplmn", map[string]any{"plmns": []string{"310410"}})
	if err != nil || b.ScriptHex != "00a4000c026f7b00d600000c130014ffffffffffffffffff" {
		t.Errorf("got %v %v", b, err)
	}
	b, err = BuildScript("rfm_read_file", map[string]any{"fid": "6f78", "length": 1, "offset": int64(1)})
	if err != nil || b.ScriptHex != "00a4000c026f7800b0000101" {
		t.Errorf("got %v %v", b, err)
	}
}

func TestUnavailableAndUnknown(t *testing.T) {
	for _, id := range []string{"ram_install_applet", "ram_delete_applet"} {
		if _, err := BuildScript(id, nil); !errors.Is(err, ErrUnavailable) {
			t.Errorf("%s: got %v, want ErrUnavailable", id, err)
		}
	}
	for _, id := range []string{"", "rfm_nope", "RFM_UPDATE_FPLMN"} {
		if _, err := BuildScript(id, map[string]any{}); !errors.Is(err, ErrUnknownTemplate) {
			t.Errorf("%q: got %v, want ErrUnknownTemplate", id, err)
		}
	}
}

func TestTemplatesAndFiles(t *testing.T) {
	ids := map[string]bool{}
	for _, tm := range Templates() {
		ids[tm.ID] = true
		if tm.Name == "" || tm.Description == "" || (tm.Category != "rfm" && tm.Category != "ram") {
			t.Errorf("template %s incomplete", tm.ID)
		}
		if tm.Available != (tm.Category == "rfm") {
			t.Errorf("template %s: available %v", tm.ID, tm.Available)
		}
		for _, p := range tm.Params {
			if paramLabels[p.Name] != p.Label {
				t.Errorf("%s.%s: label %q not in paramLabels", tm.ID, p.Name, p.Label)
			}
		}
	}
	for _, id := range []string{"rfm_update_fplmn", "rfm_update_spn", "rfm_update_file", "rfm_read_file", "ram_install_applet", "ram_delete_applet"} {
		if !ids[id] {
			t.Errorf("missing template %s", id)
		}
	}

	sizes := map[string]int{}
	for _, f := range Files() {
		sizes[f.FID] = f.Size
		if f.FID != strings.ToLower(f.FID) || len(f.FID) != 4 || f.Structure != "transparent" || f.DF != "ADF.USIM" {
			t.Errorf("file %+v", f)
		}
	}
	for fid, size := range map[string]int{"6f7b": 12, "6f46": 17, "6f07": 9, "6fad": 4, "6f31": 1, "6f38": 15, "6f78": 2, "6f7e": 11, "6f73": 14, "6f5b": 6, "6f5c": 3} {
		if sizes[fid] != size {
			t.Errorf("%s: size %d, want %d", fid, sizes[fid], size)
		}
	}
	if _, ok := sizes["2fe2"]; ok {
		t.Errorf("2FE2 is not in ADF.USIM")
	}

	// The write template offers every file but EF.IMSI; the read template offers all.
	for _, tm := range Templates() {
		for _, p := range tm.Params {
			if p.Name != "fid" {
				continue
			}
			want := len(Files())
			if tm.ID == "rfm_update_file" {
				want--
			}
			if len(p.Options) != want {
				t.Errorf("%s: %d file options, want %d", tm.ID, len(p.Options), want)
			}
		}
	}
}

func TestJSONShape(t *testing.T) {
	b, err := BuildScript("rfm_read_file", map[string]any{"fid": "6f78"})
	if err != nil {
		t.Fatal(err)
	}
	js, _ := json.Marshal(b)
	var m map[string]any
	_ = json.Unmarshal(js, &m)
	for _, k := range []string{"template_id", "summary", "script_hex", "apdus", "expect_response"} {
		if _, ok := m[k]; !ok {
			t.Errorf("Build JSON lacks %s: %s", k, js)
		}
	}
	if len(m) != 5 {
		t.Errorf("Build JSON has extra keys: %s", js)
	}
	if !strings.Contains(string(js), `"apdu_hex":"00a4000c026f78"`) {
		t.Errorf("APDU JSON: %s", js)
	}
	js, _ = json.Marshal(Templates()[0])
	for _, k := range []string{`"id":`, `"name":`, `"category":`, `"available":`, `"description":`, `"params":`, `"required":true`, `"min":1`, `"max":4`} {
		if !strings.Contains(string(js), k) {
			t.Errorf("Template JSON lacks %s: %s", k, js)
		}
	}
	js, _ = json.Marshal(Files()[0])
	if string(js) != `{"fid":"6f7b","name":"EF.FPLMN","df":"ADF.USIM","structure":"transparent","size":12,"description":"`+Files()[0].Description+`"}` {
		t.Errorf("File JSON: %s", js)
	}
}
