// Package scp81 holds the protocol pieces of GlobalPlatform Card
// Specification Amendment B v1.1.1 ("RAM over HTTP", SCP81) that a Remote
// Administration Server needs: the administration session triggering
// parameters (Table 3-3), the TS 102 226 clause 9 PUSH command, the SGP.02
// PSK identity format (2.4.4.1) and the HTTP header names and values of
// Amendment B 3.4.
package scp81

import (
	"errors"
	"fmt"
	"net/netip"
)

// Trigger TLV tags (Amendment B Table 3-3).
const (
	TagTrigger    = 0x81 // Administration session triggering parameters
	TagSDParams   = 0x83 // Security Domain parameters
	TagConnection = 0x84 // Connection parameters (OPEN CHANNEL COMPREHENSION-TLVs)
	TagSecurity   = 0x85 // Security parameters
	TagRetry      = 0x86 // Retry policy parameters
	TagHTTPPost   = 0x89 // HTTP POST parameters
	TagAdminHost  = 0x8A // "Host" header value
	TagAgentID    = 0x8B // "X-Admin-From" header value
	TagAdminURI   = 0x8C // URI of the first POST
)

// COMPREHENSION-TLV tags used in the connection parameters (TS 102 223
// clause 8 / TS 101 220 table 7.23), sent with CR = 0 as in the SGP.11
// OPEN_SCP81_SESSION template.
const (
	ctagBearerDescription = 0x35
	ctagBufferSize        = 0x39
	ctagTransportLevel    = 0x3C
	ctagOtherAddress      = 0x3E
	ctagNetworkAccessName = 0x47
	ctagTextString        = 0x0D
	ctagTimerValue        = 0x25
)

// Bearer types (TS 102 223 8.52).
const (
	BearerDefault       = 0x03
	BearerGPRS          = 0x02 // packet data service, 3GPP (TS 31.111 8.52.2)
	BearerEUTRANMapped  = 0x0B
	BearerNGRAN         = 0x0C
	TransportTCPClient  = 0x02 // TCP, UICC in client mode, remote connection (TS 102 223 8.59)
	TransportUDPClient  = 0x01
	addressTypeIPv4     = 0x21
	addressTypeIPv6     = 0x57
	maxTriggerTLVLength = 0xFFFF
)

// Connection holds the OPEN CHANNEL parameters of tag '84'.
type Connection struct {
	BearerType   byte   // BearerDefault, BearerGPRS, ...
	BearerParams []byte // bearer parameters; empty for the default bearer
	BufferSize   uint16
	// NetworkAccessName is the APN in TS 23.003 label format (length-prefixed
	// labels), e.g. "\x09GSMAeUICC". Empty: absent.
	NetworkAccessName []byte
	Transport         byte // TransportTCPClient for SCP81
	Port              uint16
	Address           netip.Addr // destination: IPv4 or IPv6
	// Login and Password are optional TEXT STRINGs; both or neither.
	Login, Password []byte
}

// Security is the tag '85' value: PSK identity and the KVN/KID of the PSK
// (Table 3-6).
type Security struct {
	Identity []byte
	KVN, KID byte
}

// Retry is the tag '86' value (Table 3-7): retry counter, waiting delay as a
// TS 102 223 8.38 Timer value TLV, and an optional failure report.
type Retry struct {
	Counter       uint16
	Hours         int
	Minutes       int
	Seconds       int
	FailureReport []byte
}

// HTTPPost is the tag '89' value; empty fields are left out so that the
// Security Domain's stored defaults apply (Amendment B 3.7).
type HTTPPost struct {
	Host    string
	AgentID string
	URI     string
}

// Trigger is the administration session triggering parameters TLV. Nil or
// empty parts are omitted: the card completes them from the triggered SD's
// parameters, then the ISD's (Amendment B 3.7).
type Trigger struct {
	Connection *Connection
	Security   *Security
	Retry      *Retry
	HTTP       *HTTPPost
}

// Encode builds the '81' TLV, the SCP80 secured data of the trigger SMS.
func (t *Trigger) Encode() ([]byte, error) {
	var sd []byte
	if t.Connection != nil {
		v, err := t.Connection.encode()
		if err != nil {
			return nil, err
		}
		sd = appendTLV(sd, TagConnection, v)
	}
	if t.Security != nil {
		v, err := t.Security.encode()
		if err != nil {
			return nil, err
		}
		sd = appendTLV(sd, TagSecurity, v)
	}
	if t.Retry != nil {
		v, err := t.Retry.encode()
		if err != nil {
			return nil, err
		}
		sd = appendTLV(sd, TagRetry, v)
	}
	if t.HTTP != nil {
		var v []byte
		if t.HTTP.Host != "" {
			v = appendTLV(v, TagAdminHost, []byte(t.HTTP.Host))
		}
		if t.HTTP.AgentID != "" {
			v = appendTLV(v, TagAgentID, []byte(t.HTTP.AgentID))
		}
		if t.HTTP.URI != "" {
			v = appendTLV(v, TagAdminURI, []byte(t.HTTP.URI))
		}
		if len(v) > 0 {
			sd = appendTLV(sd, TagHTTPPost, v)
		}
	}
	var inner []byte
	if len(sd) > 0 {
		inner = appendTLV(nil, TagSDParams, sd)
	}
	out := appendTLV(nil, TagTrigger, inner)
	if len(out) > maxTriggerTLVLength {
		return nil, fmt.Errorf("scp81: trigger of %d bytes", len(out))
	}
	return out, nil
}

func (c *Connection) encode() ([]byte, error) {
	var v []byte
	v = appendTLV(v, ctagBearerDescription, append([]byte{c.BearerType}, c.BearerParams...))
	if c.BufferSize != 0 {
		v = appendTLV(v, ctagBufferSize, []byte{byte(c.BufferSize >> 8), byte(c.BufferSize)})
	}
	if len(c.NetworkAccessName) > 0 {
		v = appendTLV(v, ctagNetworkAccessName, c.NetworkAccessName)
	}
	if (len(c.Login) > 0) != (len(c.Password) > 0) {
		return nil, errors.New("scp81: login and password must both be present or both absent")
	}
	if len(c.Login) > 0 {
		// TEXT STRING with the 8-bit data coding scheme ('04').
		v = appendTLV(v, ctagTextString, append([]byte{0x04}, c.Login...))
		v = appendTLV(v, ctagTextString, append([]byte{0x04}, c.Password...))
	}
	if c.Transport != 0 {
		v = appendTLV(v, ctagTransportLevel, []byte{c.Transport, byte(c.Port >> 8), byte(c.Port)})
	}
	if c.Address.IsValid() {
		switch {
		case c.Address.Is4():
			a := c.Address.As4()
			v = appendTLV(v, ctagOtherAddress, append([]byte{addressTypeIPv4}, a[:]...))
		default:
			a := c.Address.As16()
			v = appendTLV(v, ctagOtherAddress, append([]byte{addressTypeIPv6}, a[:]...))
		}
	}
	return v, nil
}

func (s *Security) encode() ([]byte, error) {
	if len(s.Identity) == 0 || len(s.Identity) > 0xFF {
		return nil, fmt.Errorf("scp81: PSK identity of %d bytes (1-255)", len(s.Identity))
	}
	v := []byte{byte(len(s.Identity))}
	v = append(v, s.Identity...)
	return append(v, 0x02, s.KVN, s.KID), nil
}

func (r *Retry) encode() ([]byte, error) {
	if r.Hours < 0 || r.Hours > 99 || r.Minutes < 0 || r.Minutes > 59 || r.Seconds < 0 || r.Seconds > 59 {
		return nil, fmt.Errorf("scp81: retry delay %02d:%02d:%02d out of range", r.Hours, r.Minutes, r.Seconds)
	}
	v := []byte{byte(r.Counter >> 8), byte(r.Counter)}
	// The 5-byte waiting delay is the whole Timer value COMPREHENSION-TLV
	// ('25 03 hh mm ss', TS 102 223 8.38), as SGP.11's retry variant codes it
	// ("86 {L} 00 02 A5 03 00 00 10" with CR set; we send CR = 0).
	v = append(v, ctagTimerValue, 0x03, swapBCD(r.Hours), swapBCD(r.Minutes), swapBCD(r.Seconds))
	return append(v, r.FailureReport...), nil
}

// swapBCD codes 0..99 in swapped semi-octets (TS 23.040 9.2.3.11 style, as
// TS 102 223 8.38 requires): the units digit in the high nibble.
func swapBCD(n int) byte { return byte((n%10)<<4 | (n/10)%10) }

func unswapBCD(b byte) (int, bool) {
	lo, hi := int(b&0x0F), int(b>>4)
	if lo > 9 || hi > 9 {
		return 0, false
	}
	return lo*10 + hi, true
}

// ParseTrigger decodes an administration session triggering parameters TLV.
// It is strict about structure (lengths, tags, duplicate objects) and is the
// inverse of Encode for the parts Encode knows; connection TLVs it does not
// model are kept in RawConnection.
func ParseTrigger(b []byte) (*ParsedTrigger, error) {
	tag, val, n, err := readTLV(b)
	if err != nil {
		return nil, fmt.Errorf("scp81: trigger: %w", err)
	}
	if tag != TagTrigger || n != len(b) {
		return nil, fmt.Errorf("scp81: trigger: tag %02X, %d trailing bytes", tag, len(b)-n)
	}
	pt := &ParsedTrigger{}
	if len(val) == 0 {
		return pt, nil
	}
	tag, sd, n, err := readTLV(val)
	if err != nil || tag != TagSDParams || n != len(val) {
		return nil, fmt.Errorf("scp81: trigger: expected one '83' object (%v)", err)
	}
	seen := map[byte]bool{}
	for off := 0; off < len(sd); {
		tag, v, n, err := readTLV(sd[off:])
		if err != nil {
			return nil, fmt.Errorf("scp81: trigger: %w", err)
		}
		if seen[tag] {
			return nil, fmt.Errorf("scp81: trigger: tag %02X twice", tag)
		}
		seen[tag] = true
		switch tag {
		case TagConnection:
			pt.RawConnection = v
		case TagSecurity:
			if len(v) < 1 || int(v[0])+4 != len(v) || v[0] == 0 || v[1+v[0]] != 0x02 {
				return nil, fmt.Errorf("scp81: trigger: malformed security parameters")
			}
			l := int(v[0])
			pt.Security = &Security{Identity: v[1 : 1+l], KVN: v[2+l], KID: v[3+l]}
		case TagRetry:
			if len(v) < 7 || (v[2]&0x7F) != ctagTimerValue || v[3] != 0x03 {
				return nil, fmt.Errorf("scp81: trigger: malformed retry policy")
			}
			r := &Retry{Counter: uint16(v[0])<<8 | uint16(v[1])}
			var ok1, ok2, ok3 bool
			r.Hours, ok1 = unswapBCD(v[4])
			r.Minutes, ok2 = unswapBCD(v[5])
			r.Seconds, ok3 = unswapBCD(v[6])
			if !ok1 || !ok2 || !ok3 {
				return nil, fmt.Errorf("scp81: trigger: retry delay not in semi-octets")
			}
			r.FailureReport = v[7:]
			pt.Retry = r
		case TagHTTPPost:
			p := &HTTPPost{}
			inner := map[byte]bool{}
			for o := 0; o < len(v); {
				t2, v2, n2, err := readTLV(v[o:])
				if err != nil {
					return nil, fmt.Errorf("scp81: trigger: HTTP parameters: %w", err)
				}
				if inner[t2] {
					return nil, fmt.Errorf("scp81: trigger: tag %02X twice", t2)
				}
				inner[t2] = true
				switch t2 {
				case TagAdminHost:
					p.Host = string(v2)
				case TagAgentID:
					p.AgentID = string(v2)
				case TagAdminURI:
					p.URI = string(v2)
				default:
					return nil, fmt.Errorf("scp81: trigger: unknown HTTP parameter tag %02X", t2)
				}
				o += n2
			}
			pt.HTTP = p
		default:
			return nil, fmt.Errorf("scp81: trigger: unknown tag %02X", tag)
		}
		off += n
	}
	return pt, nil
}

// ParsedTrigger is a decoded trigger.
type ParsedTrigger struct {
	RawConnection []byte // the COMPREHENSION-TLVs of '84', as sent
	Security      *Security
	Retry         *Retry
	HTTP          *HTTPPost
}

// readTLV reads a one-byte-tag BER-TLV with a 1, 2 or 3 byte length
// (Amendment B Tables 3-5 to 3-10).
func readTLV(b []byte) (tag byte, val []byte, n int, err error) {
	if len(b) < 2 {
		return 0, nil, 0, errors.New("truncated TLV")
	}
	tag = b[0]
	l, ln := int(b[1]), 1
	switch {
	case b[1] == 0x81:
		if len(b) < 3 {
			return 0, nil, 0, errors.New("truncated length")
		}
		l, ln = int(b[2]), 2
	case b[1] == 0x82:
		if len(b) < 4 {
			return 0, nil, 0, errors.New("truncated length")
		}
		l, ln = int(b[2])<<8|int(b[3]), 3
	case b[1] >= 0x80:
		return 0, nil, 0, fmt.Errorf("unsupported length byte %02X", b[1])
	}
	if l > len(b)-1-ln {
		return 0, nil, 0, fmt.Errorf("length %d exceeds the %d bytes left", l, len(b)-1-ln)
	}
	return tag, b[1+ln : 1+ln+l], 1 + ln + l, nil
}

func appendLength(b []byte, l int) []byte {
	switch {
	case l < 0x80:
		return append(b, byte(l))
	case l <= 0xFF:
		return append(b, 0x81, byte(l))
	default:
		return append(b, 0x82, byte(l>>8), byte(l))
	}
}

func appendTLV(b []byte, tag byte, v []byte) []byte {
	b = append(b, tag)
	b = appendLength(b, len(v))
	return append(b, v...)
}

// EncodeAPN codes an APN ("ota.lab") as TS 23.003 labels for the Network
// Access Name TLV.
func EncodeAPN(apn string) ([]byte, error) {
	var out []byte
	start := 0
	for i := 0; i <= len(apn); i++ {
		if i == len(apn) || apn[i] == '.' {
			label := apn[start:i]
			if len(label) == 0 || len(label) > 63 {
				return nil, fmt.Errorf("scp81: bad APN %q", apn)
			}
			out = append(out, byte(len(label)))
			out = append(out, label...)
			start = i + 1
		}
	}
	return out, nil
}
