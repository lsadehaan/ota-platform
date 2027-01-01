package smsframe

import (
	"fmt"
	"math/rand"
)

// ConcatInfo holds concatenation metadata for multi-part SMS
type ConcatInfo struct {
	RefNum byte
	Total  byte
	Part   byte
}

// FrameOTASMS puts a command packet, or a part of one, behind its UDH
// (TS 31.115 4.2 and 4.3):
//
//	one SMS:          02 70 00
//	first of several: 07 00 03 REF TOTAL 01 70 00
//	the others:       05 00 03 REF TOTAL PART
//
// Only the first SMS has the command packet identifier (70).
func FrameOTASMS(packet []byte, concat *ConcatInfo) []byte {
	return append(udh(concat), packet...)
}

func udh(concat *ConcatInfo) []byte {
	switch {
	case concat == nil:
		return []byte{2, 0x70, 0}
	case concat.Part == 1:
		return []byte{7, 0, 3, concat.RefNum, concat.Total, 1, 0x70, 0}
	default:
		return []byte{5, 0, 3, concat.RefNum, concat.Total, concat.Part}
	}
}

// SplitForConcat splits a command packet into SMS of at most maxPartSize bytes
// (TP-UD with its UDH) and frames them. More than maxParts SMS are an error.
func SplitForConcat(packet []byte, maxPartSize int, maxParts int) ([][]byte, error) {
	const single, first, other = 3, 8, 6 // length of the UDH
	if maxPartSize <= first {
		return nil, fmt.Errorf("maxPartSize %d is too small for a command packet", maxPartSize)
	}
	if len(packet) <= maxPartSize-single {
		return [][]byte{FrameOTASMS(packet, nil)}, nil
	}
	rest := len(packet) - (maxPartSize - first)
	total := 1 + (rest+maxPartSize-other-1)/(maxPartSize-other)
	if total > maxParts {
		return nil, fmt.Errorf("packet requires %d parts but maximum is %d", total, maxParts)
	}
	if total > 255 {
		return nil, fmt.Errorf("packet requires %d parts but maximum for concatenation is 255", total)
	}

	ref := byte(rand.Intn(256))
	parts := make([][]byte, 0, total)
	for i := 1; i <= total; i++ {
		c := &ConcatInfo{RefNum: ref, Total: byte(total), Part: byte(i)}
		n := min(len(packet), maxPartSize-len(udh(c)))
		parts = append(parts, FrameOTASMS(packet[:n], c))
		packet = packet[n:]
	}
	return parts, nil
}
