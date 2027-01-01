package transport

import (
	"context"
	"time"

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
	// Outstanding returns the SMSC's ids of the message's SMS that have no
	// receipt, from the message log.
	Outstanding(ctx context.Context, msgID string) ([]string, error)
	// GetCampaignStatus returns the campaign's status.
	GetCampaignStatus(ctx context.Context, campaignID string) (string, error)
	// ActiveCampaign returns the campaign that currently holds the card, or "".
	ActiveCampaign(ctx context.Context, cardID string) (string, error)
}

// MessageRef names a message that was stored as sent.
type MessageRef struct {
	MsgID      string `json:"msg_id"`
	CardID     string `json:"card_id"`
	CampaignID string `json:"campaign_id"`
}

// Owners says which engine has a card.
type Owners interface {
	// Wanted says whether the engine that has the card now still waits for the
	// message. It is true if that engine cannot be asked.
	Wanted(ctx context.Context, msg MessageRef) bool
	// Holds says whether another engine has the message and did not send all of it
	// yet. The error is that one did not answer.
	Holds(ctx context.Context, msgID string) (bool, error)
	// Alone says that this engine has all cards.
	Alone() bool
	Mine(cardID string) bool
	// Enter keeps the card here until leave is called; false: another engine
	// has it.
	Enter(cardID string) (leave func(), ok bool)
	// PassOn gives a message of the SMSC to the engine that has the card, and
	// returns nil once that one has it in hand.
	PassOn(ctx context.Context, cardID string, d *smpp.Deliver) error
	// Offer gives a receipt to the engine that sent its message, if one has.
	Offer(ctx context.Context, d *smpp.Deliver) (taken bool)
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
	// QuerySM asks where a message is.
	QuerySM(messageID string) (*smpp.QuerySMResponse, error)
	Congestion() (state int, at time.Time)
	EnquireLink(timeout time.Duration)
	Close() error
}
