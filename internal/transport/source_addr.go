package transport

import (
	"errors"
	"strconv"
	"strings"
)

// SMPP 3.4 5.2.5 and 5.2.6 values for source_addr_ton and source_addr_npi.
const (
	TONUnknown       byte = 0x00
	TONInternational byte = 0x01
	TONAlphanumeric  byte = 0x05
	NPIUnknown       byte = 0x00
	NPIISDN          byte = 0x01
)

// SourceAddress returns the source_addr, source_addr_ton and source_addr_npi for the OTA
// server address. An SMSC puts them into the TP-OA of the SMS-DELIVER, and a card may check
// the TP-OA or send its proof of receipt to it, so a number must not go out as text:
//
//   - "+" and digits: an international number, sent without the "+" (TON 1, NPI 1)
//   - digits only: an international number (TON 1, NPI 1)
//   - anything else: an alphanumeric sender (TON 5, NPI 0)
//
// ton and npi, when not empty, replace the derived values (decimal, 0 to 255), for example
// TON 0 or 2 for a national short code.
func SourceAddress(addr, ton, npi string) (string, byte, byte, error) {
	a, t, n := addr, TONAlphanumeric, NPIUnknown
	if digits := strings.TrimPrefix(addr, "+"); digits != "" && strings.Trim(digits, "0123456789") == "" {
		a, t, n = digits, TONInternational, NPIISDN
	}
	if ton != "" {
		v, err := strconv.ParseUint(ton, 10, 8)
		if err != nil {
			return "", 0, 0, errors.New("SMPP_SOURCE_ADDR_TON must be a number from 0 to 255")
		}
		t = byte(v)
	}
	if npi != "" {
		v, err := strconv.ParseUint(npi, 10, 8)
		if err != nil {
			return "", 0, 0, errors.New("SMPP_SOURCE_ADDR_NPI must be a number from 0 to 255")
		}
		n = byte(v)
	}
	return a, t, n, nil
}
