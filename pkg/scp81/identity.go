package scp81

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"strings"
)

// SGP02Identity is the PSK identity of SGP.02 v4.2 2.4.4.1 (Table 4): the
// TLVs below, sent as an upper-case hex string in UTF-8.
//
//	80 01 02        PSK format: random PSK
//	81 10 <EID>     EID (16 bytes)
//	4F xx <AID>     Security Domain AID
//	82 01 <KID>     key identifier
//	83 01 <KVN>     key version number
type SGP02Identity struct {
	EID   [16]byte
	SDAID []byte // 5 to 16 bytes
	KID   byte
	KVN   byte
}

// IdentityFormatSGP02 and IdentityFormatOpaque name the two identity kinds a
// RAS looks up: SGP.02 identities are matched on their decoded content (hex
// case does not matter), other identities byte for byte.
const (
	IdentityFormatSGP02  = "sgp02"
	IdentityFormatOpaque = "opaque"
)

// Encode returns the TLV bytes.
func (id SGP02Identity) Encode() ([]byte, error) {
	if len(id.SDAID) < 5 || len(id.SDAID) > 16 {
		return nil, fmt.Errorf("scp81: SD AID of %d bytes (5-16)", len(id.SDAID))
	}
	b := []byte{0x80, 0x01, 0x02, 0x81, 0x10}
	b = append(b, id.EID[:]...)
	b = append(b, 0x4F, byte(len(id.SDAID)))
	b = append(b, id.SDAID...)
	return append(b, 0x82, 0x01, id.KID, 0x83, 0x01, id.KVN), nil
}

// String returns the identity as sent in ClientKeyExchange: upper-case hex.
func (id SGP02Identity) String() string {
	b, err := id.Encode()
	if err != nil {
		return ""
	}
	return strings.ToUpper(hex.EncodeToString(b))
}

// ParseSGP02Identity recognises an SGP.02 identity: hex digits (either
// case) whose bytes are exactly the TLVs above, in that order.
func ParseSGP02Identity(raw []byte) (*SGP02Identity, bool) {
	if len(raw)%2 != 0 || len(raw) < 2*34 || len(raw) > 2*45 {
		return nil, false
	}
	b := make([]byte, len(raw)/2)
	if _, err := hex.Decode(b, raw); err != nil {
		return nil, false
	}
	if !bytes.HasPrefix(b, []byte{0x80, 0x01, 0x02, 0x81, 0x10}) {
		return nil, false
	}
	id := &SGP02Identity{}
	copy(id.EID[:], b[5:21])
	rest := b[21:]
	if len(rest) < 2 || rest[0] != 0x4F {
		return nil, false
	}
	l := int(rest[1])
	if l < 5 || l > 16 || len(rest) != 2+l+6 {
		return nil, false
	}
	id.SDAID = append([]byte{}, rest[2:2+l]...)
	t := rest[2+l:]
	if t[0] != 0x82 || t[1] != 0x01 || t[3] != 0x83 || t[4] != 0x01 {
		return nil, false
	}
	id.KID, id.KVN = t[2], t[5]
	return id, true
}

// LookupKey returns the key under which a RAS stores and finds an identity:
// "sgp02:" + the decoded TLV bytes for a recognised SGP.02 identity (so hex
// case is irrelevant), "opaque:" + the exact bytes otherwise. The format is
// returned as well.
func LookupKey(raw []byte) (key []byte, format string) {
	if id, ok := ParseSGP02Identity(raw); ok {
		b, _ := id.Encode()
		return append([]byte(IdentityFormatSGP02+":"), b...), IdentityFormatSGP02
	}
	return append([]byte(IdentityFormatOpaque+":"), raw...), IdentityFormatOpaque
}

// EIDFromDigits converts a 32-digit EID into its 16 bytes (two digits per
// byte, first digit in the high nibble, as in the SGP.02 example).
func EIDFromDigits(s string) ([16]byte, error) {
	var eid [16]byte
	if len(s) != 32 {
		return eid, fmt.Errorf("scp81: EID must have 32 digits, got %d", len(s))
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return eid, fmt.Errorf("scp81: EID must be decimal digits")
		}
	}
	b, err := hex.DecodeString(s)
	if err != nil {
		return eid, err
	}
	copy(eid[:], b)
	return eid, nil
}

// AgentID returns the SGP.02 2.4.4.2 Agent ID ("X-Admin-From"):
// //se-id/eid/<EID>;//aa-id/aid/<RID>/<PIX>.
func AgentID(eidDigits string, aid []byte) string {
	return "//se-id/eid/" + eidDigits + ";//aa-id/aid/" + FormatAID(aid)[len("//aid/"):]
}

// FormatAID codes an AID as Amendment B 3.4.2 requires for
// X-Admin-Targeted-Application: //aid/<RID>/<PIX>, RID exactly 10 hex
// characters, PIX 0 to 22 (upper-case hex, as in the specification's
// examples).
func FormatAID(aid []byte) string {
	if len(aid) < 5 {
		return "//aid/" + strings.ToUpper(hex.EncodeToString(aid)) + "/"
	}
	return "//aid/" + strings.ToUpper(hex.EncodeToString(aid[:5])) + "/" + strings.ToUpper(hex.EncodeToString(aid[5:]))
}

// ParseAID decodes //aid/<RID>/<PIX>.
func ParseAID(s string) ([]byte, error) {
	rest, ok := strings.CutPrefix(s, "//aid/")
	if !ok {
		return nil, fmt.Errorf("scp81: %q is not //aid/<RID>/<PIX>", s)
	}
	rid, pix, ok := strings.Cut(rest, "/")
	if !ok || len(rid) != 10 || len(pix) > 22 || len(pix)%2 != 0 {
		return nil, fmt.Errorf("scp81: %q: RID must be 10 hex characters, PIX 0-22", s)
	}
	b, err := hex.DecodeString(rid + pix)
	if err != nil {
		return nil, fmt.Errorf("scp81: %q: %w", s, err)
	}
	return b, nil
}
