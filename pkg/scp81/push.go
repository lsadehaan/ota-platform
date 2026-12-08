package scp81

import "fmt"

// PUSH P2 values (TS 102 226 9.2.0, P1 = '01').
const (
	PushOpenChannel = 0x01
	PushCATTPLink   = 0x02
	PushTCP         = 0x03
	PushIdentPacket = 0x04
)

// PushAPDU builds the PUSH command '80 EC 01 P2 Lc data' (TS 102 226 9.2).
func PushAPDU(p2 byte, data []byte) ([]byte, error) {
	if len(data) == 0 || len(data) > 255 {
		return nil, fmt.Errorf("scp81: PUSH data of %d bytes (1-255)", len(data))
	}
	out := []byte{0x80, 0xEC, 0x01, p2, byte(len(data))}
	return append(out, data...), nil
}

// PushOpenChannelAPDU builds a PUSH "request for BIP channel opening" with
// the OPEN CHANNEL data objects of c (TS 102 226 9.2.1).
func PushOpenChannelAPDU(c *Connection) ([]byte, error) {
	data, err := c.encode()
	if err != nil {
		return nil, err
	}
	return PushAPDU(PushOpenChannel, data)
}

// PushCATTPAPDU builds a PUSH "request for CAT_TP link establishment"
// (TS 102 226 9.2.2): destination port (transport protocol type 0), optional
// max SDU size, optional identification data (nil: absent, the card uses its
// ICCID; empty non-nil: zero length).
func PushCATTPAPDU(port uint16, maxSDU uint16, ident []byte) ([]byte, error) {
	data := appendTLV(nil, ctagTransportLevel, []byte{0x00, byte(port >> 8), byte(port)})
	if maxSDU != 0 {
		data = appendTLV(data, ctagBufferSize, []byte{byte(maxSDU >> 8), byte(maxSDU)})
	}
	if ident != nil {
		data = appendTLV(data, 0x36, ident) // Channel data
	}
	return PushAPDU(PushCATTPLink, data)
}
