package store

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// CampaignStats holds the counts of the latest state of each card in a
// campaign (the campaign_stats view).
type CampaignStats struct {
	Total      int64
	Pending    int64
	Queued     int64
	InProgress int64
	Completed  int64
	Failed     int64
	Unknown    int64 // the last command may have run on the card
	Skipped    int64
}

// TotalsError: the stored totals of a campaign differ from its card states.
type TotalsError struct{ Totals, States CampaignStats }

func (e *TotalsError) Error() string {
	return fmt.Sprintf("the campaign's totals are %+v, its card states say %+v", e.Totals, e.States)
}

// CampaignCardFilter selects cards of one campaign by their status.
type CampaignCardFilter struct {
	CampaignID uuid.UUID
	Status     string // empty = all
	Page       int
	PageSize   int
}

// CampaignCardView is the latest state of one card in a campaign, joined with
// the card's identity and the PoR of its last message.
type CampaignCardView struct {
	CardID      uuid.UUID
	ICCID       string
	IMSI        string
	MSISDN      string
	Status      string // persisted status
	CurrentStep int    // command sequence
	RetryCount  int
	LastMsgID   *uuid.UUID
	LastError   string
	UpdatedAt   time.Time
	PoR         json.RawMessage // the PoR of LastMsgID, or nil
}

// CardStateRecord represents the latest execution state of a card.
type CardStateRecord struct {
	CardID        uuid.UUID  `json:"card_id"`
	CampaignID    *uuid.UUID `json:"campaign_id"`
	Status        string     `json:"status"`
	CurrentStep   int        `json:"current_step"`
	RetryCount    int        `json:"retry_count"`
	LastMsgID     *uuid.UUID `json:"last_msg_id"`
	LastErrorText string     `json:"last_error"`
	UpdatedAt     time.Time  `json:"updated_at"`
}

// MessageRecord is one message with the card's identity.
type MessageRecord struct {
	ID             uuid.UUID
	CampaignID     *uuid.UUID
	CardID         uuid.UUID
	MSISDN         string // the message's MSISDN, else the card's
	ICCID          string
	Direction      string
	Status         string
	SMPPMessageID  *string
	DLRStatus      *string
	CounterHex     *string
	RawPayload     []byte
	SecuredPayload []byte
	DeliverReport  []byte
	ErrorCode      *string
	MTID           *uuid.UUID
	MOID           *uuid.UUID
	Transport      *string
	ServingNode    *string // MT: serving MSC/VLR reported in the receipt
	PoR            json.RawMessage
	CreatedAt      time.Time
	UpdatedAt      time.Time
}

// MessageFilter defines query parameters for message listing. Zero values do
// not filter.
type MessageFilter struct {
	CampaignID *uuid.UUID
	CardID     *uuid.UUID
	MSISDN     string
	Direction  string
	Status     string
	From       time.Time
	To         time.Time
	Page       int
	PageSize   int
}

// ErrorCount is an aggregated error summary entry.
type ErrorCount struct {
	Key   string `json:"key"`
	Count int64  `json:"count"`
}

// CampaignErrorCount is the number of failed cards of one campaign.
type CampaignErrorCount struct {
	CampaignID   uuid.UUID `json:"campaign_id"`
	CampaignName string    `json:"campaign_name"`
	FailedCount  int64     `json:"failed_count"`
}

// ErrorSummary groups recent message errors and campaigns with failed cards.
type ErrorSummary struct {
	StatusErrors   []ErrorCount         `json:"status_errors"`
	DLRErrors      []ErrorCount         `json:"dlr_errors"`
	PoRErrors      []ErrorCount         `json:"por_errors"`
	CampaignErrors []CampaignErrorCount `json:"campaign_errors"`
}

// ThroughputPoint is a time-series throughput metric.
type ThroughputPoint struct {
	Timestamp time.Time `json:"timestamp"`
	Sent      float64   `json:"sent"`
	Delivered float64   `json:"delivered"`
	Failed    float64   `json:"failed"`
	Unknown   float64   `json:"unknown"`
}

// MessageMetrics holds aggregate message counts. Unknown: the SMSC cannot say
// whether the phone got the message.
type MessageMetrics struct {
	Total       int64
	MT          int64
	MO          int64
	Delivered   int64
	Undelivered int64
	Unknown     int64
}

// CardCounterRecord holds a counter value for a (card, application) pair.
type CardCounterRecord struct {
	CardID        string
	ApplicationID string
	CounterValue  int64
}

// CampaignWork is what the engine has in memory for a campaign.
type CampaignWork struct {
	CampaignID string         `json:"campaign_id"`
	ToPlan     int            `json:"to_plan"` // cards the planner has not been given yet
	Cards      map[string]int `json:"cards"`   // cards something has happened to, by status
}
