package smsframe

import (
	"errors"
	"fmt"
)

// DeliverReport is a decoded SMS-DELIVER-REPORT TPDU (3GPP TS 23.040
// 9.2.2.1a), as a handset returns it for an SMS-DELIVER: with RP-ACK it has
// no TP-FCS, with RP-ERROR it does. For SIM data download (PID 7F) the user
// data carries the card's response packet (ETSI TS 102 225 / TS 31.115).
type DeliverReport struct {
	Error bool // RP-ERROR form (TP-FCS present)
	FCS   byte // TP-Failure-Cause, when Error
	UDHI  bool
	PID   *byte
	DCS   *byte
	UD    []byte // TP-UD including its header, when present
}

// ParseDeliverReport decodes a TPDU. isError selects the RP-ERROR form (the
// receipt reported a failure); the two forms differ only by TP-FCS.
func ParseDeliverReport(tpdu []byte, isError bool) (*DeliverReport, error) {
	if len(tpdu) < 1 {
		return nil, errors.New("empty SMS-DELIVER-REPORT")
	}
	r := &DeliverReport{Error: isError, UDHI: tpdu[0]&0x40 != 0}
	if tpdu[0]&0x03 != 0x00 {
		return nil, fmt.Errorf("not an SMS-DELIVER-REPORT (TP-MTI %d)", tpdu[0]&0x03)
	}
	i := 1
	if isError {
		if len(tpdu) < 2 {
			return nil, errors.New("SMS-DELIVER-REPORT without TP-FCS")
		}
		r.FCS = tpdu[1]
		i = 2
	}
	if i >= len(tpdu) {
		return r, nil // TP-PI is mandatory, but an empty report still says enough
	}
	pi := tpdu[i]
	i++
	if pi&0x01 != 0 {
		if i >= len(tpdu) {
			return nil, errors.New("SMS-DELIVER-REPORT: TP-PID missing")
		}
		v := tpdu[i]
		r.PID = &v
		i++
	}
	if pi&0x02 != 0 {
		if i >= len(tpdu) {
			return nil, errors.New("SMS-DELIVER-REPORT: TP-DCS missing")
		}
		v := tpdu[i]
		r.DCS = &v
		i++
	}
	if pi&0x04 != 0 {
		if i >= len(tpdu) {
			return nil, errors.New("SMS-DELIVER-REPORT: TP-UDL missing")
		}
		udl := int(tpdu[i])
		i++
		ud := tpdu[i:]
		// UDL counts octets unless the data is GSM 7-bit (DCS absent = 00).
		// OTA user data is 8-bit.
		dcs := byte(0)
		if r.DCS != nil {
			dcs = *r.DCS
		}
		sevenBit := (dcs&0xc0 == 0x00 && dcs&0x0c == 0x00) || (dcs&0xf0 == 0xf0 && dcs&0x04 == 0)
		if !sevenBit {
			if udl > len(ud) {
				return nil, fmt.Errorf("SMS-DELIVER-REPORT: TP-UDL %d but %d octets", udl, len(ud))
			}
			ud = ud[:udl]
		}
		r.UD = ud
	}
	return r, nil
}

// FCSText names a TP-Failure-Cause value (TS 23.040 9.2.3.22).
func FCSText(fcs byte) string {
	switch fcs {
	case 0x80:
		return "telematic interworking not supported"
	case 0x81:
		return "short message type 0 not supported"
	case 0x82:
		return "cannot replace short message"
	case 0x8F:
		return "unspecified TP-PID error"
	case 0x90:
		return "data coding scheme not supported"
	case 0x91:
		return "message class not supported"
	case 0x9F:
		return "unspecified TP-DCS error"
	case 0xC0:
		return "command cannot be actioned"
	case 0xC1:
		return "command unsupported"
	case 0xCF:
		return "unspecified TP-Command error"
	case 0xD0:
		return "TPDU not supported"
	case 0xD3:
		return "memory capacity exceeded"
	case 0xD4:
		return "SIM application toolkit busy"
	case 0xD5:
		return "SIM data download error"
	case 0xFF:
		return "unspecified error"
	}
	return "error"
}
