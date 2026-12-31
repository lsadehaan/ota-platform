package pipeline

import (
	"ota-platform/pkg/gsm0348"
	"ota-platform/pkg/smsframe"
)

// PoRInReport returns the card's response packet in an SMS-DELIVER-REPORT that
// came with a receipt of this status, or nil if there is none.
func PoRInReport(tpdu []byte, status string) ([]byte, error) {
	rep, err := smsframe.ParseDeliverReport(tpdu, status != "DELIVRD")
	if err != nil {
		return nil, err
	}
	// TS 31.115 4.1: a response packet from the UICC may arrive without
	// TP-UDHI; it is treated as if the bit were set.
	if udh, _ := gsm0348.SplitResponseUD(rep.UD); udh == nil {
		return nil, nil
	}
	return rep.UD, nil
}
