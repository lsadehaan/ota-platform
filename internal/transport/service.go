package transport

import (
	"context"

	"github.com/idnteq/go-smsc/smpp"
	"ota-platform/internal/execstate"
)

// CoordinationStore captures the transport coordination operations.
type CoordinationStore interface {
	// FindMT returns the MT submitted with this SMSC message id (from the
	// message log, of the last execstate.MessageLife), or nil.
	FindMT(ctx context.Context, smppMsgID string) (*execstate.SMPPMapping, error)
	// PartReceipts returns the receipts stored for the parts of a message.
	PartReceipts(ctx context.Context, msgID string) ([]execstate.PartReceipt, error)
	// ActiveCampaign returns the campaign that currently holds the card, or "".
	ActiveCampaign(ctx context.Context, cardID string) (string, error)
}

// MSISDNResolver resolves an MSISDN to a card ID for MO correlation.
type MSISDNResolver interface {
	LookupCardByMSISDN(ctx context.Context, msisdn string) (string, error)
}

type SMPPClient interface {
	Connect(ctx context.Context) error
	ActiveConnections() int
	// WindowUtilization is the share of the SMPP window in use, 0 to 1.
	WindowUtilization() float64
	Submit(req *smpp.SubmitRequest) (*smpp.SubmitResponse, error)
	Close() error
}
