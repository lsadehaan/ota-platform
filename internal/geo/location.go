package geo

import (
	"fmt"
	"strings"
)

// Located says where a SIM's position on the globe comes from.
type Located int16

const (
	LocatedNone   Located = 0 // no position: counted in the totals, not on the map
	LocatedSwitch Located = 1 // centre of the area of its serving MSC/VLR
	LocatedCell   Located = 2 // its radio cell
)

// RadioCell is a cell identity reported by the SIM (TS 102 223 Location
// Information), in the numbering of the operator's cell table: for UMTS the
// cell is RNC-id × 65536 + C-id, for LTE the 28-bit ECI, for NR the 36-bit NCI.
type RadioCell struct {
	MCC, MNC int
	Area     int   // LAC or TAC
	Cell     int64 // see above
	Radio    string
}

// Label is the cell's text form, "mcc-mnc-area-cell".
func (c RadioCell) Label() string {
	return fmt.Sprintf("%d-%d-%d-%d", c.MCC, c.MNC, c.Area, c.Cell)
}

// Location Information (TS 102 223 8.19, TS 31.111 8.19) and Access
// Technology (8.61) COMPREHENSION-TLV tags, without and with the CR bit.
const (
	tagLocationInfo     = 0x13
	tagAccessTechnology = 0x3F
)

// Access technology values (TS 101 220 7.2).
const (
	atGSM    = 0x00
	atUTRAN  = 0x03
	atEUTRAN = 0x08
	atNGRAN  = 0x0A
)

// ParseLocationInfo finds a Location Information TLV in the response data of a
// command (the R-APDU data in the PoR), as returned by an applet that ran
// PROVIDE LOCAL INFORMATION (location information, and optionally access
// technology) and answers with the terminal's TLVs. The data must be a list of
// COMPREHENSION-TLVs; anything else gives ok false.
func ParseLocationInfo(data []byte) (RadioCell, bool) {
	var loc []byte
	at := -1
	for i := 0; i < len(data); {
		tag := data[i] & 0x7F
		i++
		if i >= len(data) {
			return RadioCell{}, false
		}
		n := int(data[i])
		i++
		if n == 0x81 {
			if i >= len(data) {
				return RadioCell{}, false
			}
			n = int(data[i])
			i++
		} else if n > 0x7F {
			return RadioCell{}, false
		}
		if i+n > len(data) {
			return RadioCell{}, false
		}
		v := data[i : i+n]
		i += n
		switch tag {
		case tagLocationInfo:
			loc = v
		case tagAccessTechnology:
			if len(v) > 0 {
				at = int(v[0])
			}
		}
	}
	if loc == nil {
		return RadioCell{}, false
	}
	return decodeLocationInfo(loc, at)
}

func decodeLocationInfo(v []byte, at int) (RadioCell, bool) {
	if len(v) < 7 {
		return RadioCell{}, false
	}
	mcc, mnc, ok := decodePLMN(v[0:3])
	if !ok {
		return RadioCell{}, false
	}
	c := RadioCell{MCC: mcc, MNC: mnc}
	switch {
	case len(v) == 7: // GSM: LAC, CI
		c.Area = int(v[3])<<8 | int(v[4])
		c.Cell = int64(v[5])<<8 | int64(v[6])
		c.Radio = "GSM"
	case len(v) == 9 && (at == atEUTRAN || (at < 0 && v[8]&0x0F == 0x0F)):
		// E-UTRAN: TAC, 28-bit ECI followed by 4 bits of 1.
		c.Area = int(v[3])<<8 | int(v[4])
		c.Cell = (int64(v[5])<<24 | int64(v[6])<<16 | int64(v[7])<<8 | int64(v[8])) >> 4
		c.Radio = "LTE"
	case len(v) == 9: // UTRAN: LAC, C-id, extended cell id (RNC-id)
		c.Area = int(v[3])<<8 | int(v[4])
		c.Cell = (int64(v[7])<<8|int64(v[8]))<<16 | int64(v[5])<<8 | int64(v[6])
		c.Radio = "UMTS"
	case len(v) == 11 && (at == atNGRAN || at < 0): // NG-RAN: 3-byte TAC, 36-bit NCI followed by 4 bits of 1
		c.Area = int(v[3])<<16 | int(v[4])<<8 | int(v[5])
		var nci int64
		for _, b := range v[6:11] {
			nci = nci<<8 | int64(b)
		}
		c.Cell = nci >> 4
		c.Radio = "NR"
	default:
		return RadioCell{}, false
	}
	return c, true
}

// decodePLMN reads MCC and MNC (TS 24.008 10.5.1.3).
func decodePLMN(b []byte) (mcc, mnc int, ok bool) {
	d := []byte{b[0] & 0x0F, b[0] >> 4, b[1] & 0x0F, b[2] & 0x0F, b[2] >> 4, b[1] >> 4}
	for i := 0; i < 5; i++ {
		if d[i] > 9 {
			return 0, 0, false
		}
	}
	mcc = int(d[0])*100 + int(d[1])*10 + int(d[2])
	mnc = int(d[3])*10 + int(d[4])
	if d[5] <= 9 {
		mnc = mnc*10 + int(d[5])
	} else if d[5] != 0x0F {
		return 0, 0, false
	}
	return mcc, mnc, true
}

// Switch is one row of the operator's serving switch table.
type Switch struct {
	GTPrefix string  `json:"gt_prefix"`
	Name     string  `json:"name"`
	Region   string  `json:"region"`
	Lat      float64 `json:"lat"`
	Lon      float64 `json:"lon"`
}

// SwitchTable finds the switch of a global title by its longest prefix.
type SwitchTable struct {
	byPrefix map[string]Switch
	maxLen   int
}

// NewSwitchTable builds the lookup.
func NewSwitchTable(rows []Switch) *SwitchTable {
	t := &SwitchTable{byPrefix: make(map[string]Switch, len(rows))}
	for _, r := range rows {
		t.byPrefix[r.GTPrefix] = r
		if len(r.GTPrefix) > t.maxLen {
			t.maxLen = len(r.GTPrefix)
		}
	}
	return t
}

// Len is the number of rows.
func (t *SwitchTable) Len() int { return len(t.byPrefix) }

// Lookup returns the switch whose prefix is the longest match of gt.
func (t *SwitchTable) Lookup(gt string) (Switch, bool) {
	gt = NormalizeGT(gt)
	n := len(gt)
	if n > t.maxLen {
		n = t.maxLen
	}
	for ; n > 0; n-- {
		if s, ok := t.byPrefix[gt[:n]]; ok {
			return s, true
		}
	}
	return Switch{}, false
}

// NormalizeGT keeps the digits of a global title (no plus, no filler, no NUL).
func NormalizeGT(gt string) string {
	var b strings.Builder
	for _, r := range gt {
		if r >= '0' && r <= '9' {
			b.WriteRune(r)
		}
	}
	return b.String()
}
