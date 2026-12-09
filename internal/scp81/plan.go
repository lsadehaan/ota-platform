package scp81

import (
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"ota-platform/pkg/expanded"
	"ota-platform/pkg/rfm"
	"ota-platform/pkg/scp81"
)

// Step kinds.
const (
	KindRAM    = "ram"     // card content management (GP commands), application/vnd.globalplatform.card-content-mgt
	KindRFM    = "rfm"     // remote file management, application/vnd.etsi.scp.command-data
	KindPutKey = "put_key" // PUT KEY of a pending key set, built at session time (keys never in the plan)
)

// Step is one script of an admin session: one HTTP response carrying an
// expanded-format command script (TS 102 226 5.2, indefinite length as
// SGP.02 2.4.4.4 requires).
type Step struct {
	Name string `json:"name"`
	Kind string `json:"kind"`
	// Target is the X-Admin-Targeted-Application (//aid/<RID>/<PIX>); empty
	// for the Security Domain of the session.
	Target    string `json:"target,omitempty"`
	ScriptHex string `json:"script_hex,omitempty"`
	// RotateKVN is the key version a put_key step loads (its keys are the
	// card's pending key set with that KVN).
	RotateKVN int `json:"rotate_kvn,omitempty"`
}

// Plan is the SCP81 part of a campaign: the scripts of every admin session.
// It is stored in campaigns.template_params under "scp81".
type Plan struct {
	Steps []Step `json:"steps"`
}

// ContentType returns the HTTP Content-Type of the step's script.
func (s *Step) ContentType() string {
	if s.Kind == KindRFM {
		return scp81.ContentTypeRFM
	}
	return scp81.ContentTypeRAM
}

// Validate checks a plan (scripts parse, targets are AIDs, kinds known).
func (p *Plan) Validate() error {
	if len(p.Steps) == 0 {
		return errors.New("an SCP81 plan needs at least one script")
	}
	if len(p.Steps) > 32 {
		return errors.New("an SCP81 plan has at most 32 scripts")
	}
	for i, s := range p.Steps {
		n := i + 1
		if s.Target != "" {
			if _, err := scp81.ParseAID(s.Target); err != nil {
				return fmt.Errorf("script %d: %v", n, err)
			}
		}
		switch s.Kind {
		case KindRAM, KindRFM:
			b, err := hex.DecodeString(s.ScriptHex)
			if err != nil {
				return fmt.Errorf("script %d: script_hex is not hex", n)
			}
			if _, err := expanded.ParseScript(b); err != nil {
				return fmt.Errorf("script %d: %v", n, err)
			}
			if s.RotateKVN != 0 {
				return fmt.Errorf("script %d: rotate_kvn is only for put_key", n)
			}
		case KindPutKey:
			if s.RotateKVN < 1 || s.RotateKVN > 0x7F || s.ScriptHex != "" || s.Target != "" {
				return fmt.Errorf("script %d: put_key takes rotate_kvn 1-127 and nothing else", n)
			}
		default:
			return fmt.Errorf("script %d: kind must be ram, rfm or put_key", n)
		}
	}
	return nil
}

// TemplateParam describes a template input (same shape as the RFM templates).
type TemplateParam struct {
	Name     string `json:"name"`
	Label    string `json:"label"`
	Type     string `json:"type"`
	Required bool   `json:"required"`
	Help     string `json:"help,omitempty"`
	Default  any    `json:"default,omitempty"`
}

// Template is an SCP81 campaign template.
type Template struct {
	ID          string          `json:"id"`
	Name        string          `json:"name"`
	Category    string          `json:"category"`
	Available   bool            `json:"available"`
	Description string          `json:"description"`
	Params      []TemplateParam `json:"params"`
}

// Templates lists the SCP81 templates. Every SCP81 campaign also needs the
// trigger application (application_id: the Security Domain TAR, e.g.
// B20100, with its SCP80 keys).
func Templates() []Template {
	rfmAID := TemplateParam{Name: "rfm_aid", Label: "RFM application AID", Type: "hex",
		Help: "AID of the RFM application of ADF.USIM (X-Admin-Targeted-Application). Empty: the engine default."}
	return []Template{
		{ID: "scp81_rfm_read_file", Name: "Read a file over HTTPS (SCP81)", Category: "scp81", Available: true,
			Description: "Trigger an admin session by SMS and read bytes from a USIM file over TLS-PSK.",
			Params: []TemplateParam{
				{Name: "fid", Label: "File", Type: "fid", Required: true},
				{Name: "offset", Label: "Offset", Type: "int", Default: 0},
				{Name: "length", Label: "Length", Type: "int"},
				rfmAID,
			}},
		{ID: "scp81_rfm_update_file", Name: "Write bytes to a file over HTTPS (SCP81)", Category: "scp81", Available: true,
			Description: "Trigger an admin session by SMS and write bytes into a USIM file over TLS-PSK.",
			Params: []TemplateParam{
				{Name: "fid", Label: "File", Type: "fid", Required: true},
				{Name: "offset", Label: "Offset", Type: "int", Default: 0},
				{Name: "data", Label: "Data", Type: "hex", Required: true},
				rfmAID,
			}},
		{ID: "scp81_get_data", Name: "Read card data over HTTPS (SCP81)", Category: "scp81", Available: true,
			Description: "GET DATA on the Security Domain, e.g. tag 00E0 (key information) or 0066 (card data).",
			Params:      []TemplateParam{{Name: "tag", Label: "Tag", Type: "hex", Required: true, Help: "Two bytes, e.g. 00E0."}}},
		{ID: "scp81_rotate_psk", Name: "Rotate the SCP81 PSK", Category: "scp81", Available: true,
			Description: "Load the card's pending SCP81 key set (PSK and DEK) with PUT KEY over the current TLS session, then make it the active key set.",
			Params:      []TemplateParam{{Name: "kvn", Label: "New key version", Type: "hex", Required: true, Help: "One byte, e.g. 41. The card needs a pending key set with this version."}}},
		{ID: "scp81_script", Name: "Custom SCP81 scripts", Category: "scp81", Available: true,
			Description: "One or more expanded-format scripts, each with a kind (ram, rfm, put_key) and an optional target AID.",
			Params:      []TemplateParam{{Name: "steps", Label: "Scripts", Type: "scp81_steps", Required: true}}},
	}
}

// IsTemplate reports whether id is an SCP81 template.
func IsTemplate(id string) bool { return strings.HasPrefix(id, "scp81_") }

// BuildPlan builds the plan of an SCP81 template.
func BuildPlan(id string, params map[string]any, defaultRFMAID []byte) (*Plan, string, error) {
	var p Plan
	var summary string
	switch id {
	case "scp81_rfm_read_file", "scp81_rfm_update_file":
		aid := defaultRFMAID
		rp := map[string]any{}
		for k, v := range params {
			if k == "rfm_aid" {
				s, _ := v.(string)
				if s != "" {
					b, err := hex.DecodeString(s)
					if err != nil || len(b) < 5 || len(b) > 16 {
						return nil, "", fmt.Errorf("rfm_aid: 5 to 16 bytes, hex")
					}
					aid = b
				}
				continue
			}
			rp[k] = v
		}
		if len(aid) == 0 {
			return nil, "", errors.New("rfm_aid: no RFM application AID given and no engine default (SCP81_RFM_AID)")
		}
		b, err := rfm.BuildScript(strings.TrimPrefix(id, "scp81_"), rp)
		if err != nil {
			return nil, "", err
		}
		script, err := apdusToScript(b.APDUs)
		if err != nil {
			return nil, "", err
		}
		p.Steps = []Step{{Name: b.Summary, Kind: KindRFM, Target: scp81.FormatAID(aid), ScriptHex: hex.EncodeToString(script)}}
		summary = b.Summary + " (SCP81)"
	case "scp81_get_data":
		tag, err := hexParam(params, "tag", 2)
		if err != nil {
			return nil, "", err
		}
		script, err := expanded.EncodeAPDUs(expanded.Indefinite, []byte{0x80, 0xCA, tag[0], tag[1], 0x00})
		if err != nil {
			return nil, "", err
		}
		summary = fmt.Sprintf("GET DATA %X over SCP81", tag)
		p.Steps = []Step{{Name: summary, Kind: KindRAM, ScriptHex: hex.EncodeToString(script)}}
	case "scp81_rotate_psk":
		kvn, err := hexParam(params, "kvn", 1)
		if err != nil {
			return nil, "", err
		}
		summary = fmt.Sprintf("Rotate the SCP81 PSK to key version %02X", kvn[0])
		p.Steps = []Step{{Name: summary, Kind: KindPutKey, RotateKVN: int(kvn[0])}}
	case "scp81_script":
		raw, ok := params["steps"].([]any)
		if !ok {
			return nil, "", errors.New("steps: a list of scripts")
		}
		for i, r := range raw {
			m, ok := r.(map[string]any)
			if !ok {
				return nil, "", fmt.Errorf("steps[%d]: an object", i)
			}
			s := Step{}
			s.Name, _ = m["name"].(string)
			s.Kind, _ = m["kind"].(string)
			s.Target, _ = m["target"].(string)
			s.ScriptHex, _ = m["script_hex"].(string)
			s.ScriptHex = strings.ToLower(s.ScriptHex)
			switch v := m["rotate_kvn"].(type) {
			case float64:
				s.RotateKVN = int(v)
			case string:
				n, err := strconv.ParseUint(v, 16, 8)
				if err != nil {
					return nil, "", fmt.Errorf("steps[%d].rotate_kvn: one byte, hex", i)
				}
				s.RotateKVN = int(n)
			}
			if s.Name == "" {
				s.Name = fmt.Sprintf("Script %d", i+1)
			}
			p.Steps = append(p.Steps, s)
		}
		summary = fmt.Sprintf("%d SCP81 script(s)", len(p.Steps))
	default:
		return nil, "", fmt.Errorf("unknown SCP81 template %q", id)
	}
	if err := p.Validate(); err != nil {
		return nil, "", err
	}
	return &p, summary, nil
}

func hexParam(params map[string]any, name string, n int) ([]byte, error) {
	s, _ := params[name].(string)
	b, err := hex.DecodeString(s)
	if err != nil || len(b) != n {
		return nil, fmt.Errorf("%s: %d byte(s), hex", name, n)
	}
	return b, nil
}

func apdusToScript(apdus []rfm.APDU) ([]byte, error) {
	raw := make([][]byte, len(apdus))
	for i, a := range apdus {
		b, err := hex.DecodeString(a.Hex)
		if err != nil {
			return nil, err
		}
		raw[i] = b
	}
	return expanded.EncodeAPDUs(expanded.Indefinite, raw...)
}
