package pipeline

import (
	"context"
	"time"
)

// PublishFuture represents a pending async publish. Call Await to block until
// the broker acknowledges (or rejects) the message.
type PublishFuture struct {
	ch chan error
}

// Await blocks until the publish completes or the context is cancelled.
func (f *PublishFuture) Await(ctx context.Context) error {
	if f == nil {
		return nil
	}
	select {
	case err := <-f.ch:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// ResolvedFuture creates a pre-resolved future (for test mocks and sync paths).
func ResolvedFuture(err error) *PublishFuture {
	f := &PublishFuture{ch: make(chan error, 1)}
	f.ch <- err
	return f
}

// BatchItem represents a single message in a batch publish operation.
type BatchItem struct {
	Key   string
	Value interface{}
}

// SendSMSMessage is produced to request sending an OTA SMS.
type SendSMSMessage struct {
	MsgID      string    `json:"msg_id"`
	CampaignID string    `json:"campaign_id"`
	CardID     string    `json:"card_id"`
	MSISDN     string    `json:"msisdn"`
	TON        byte      `json:"ton"`
	NPI        byte      `json:"npi"`
	DataCoding byte      `json:"data_coding"`
	ProtocolID byte      `json:"protocol_id"`
	ESMClass   byte      `json:"esm_class"`
	Parts      []SMSPart `json:"parts"`
}

// SMSPart represents one segment of a concatenated SMS.
type SMSPart struct {
	Sequence int    `json:"sequence"`
	Total    int    `json:"total"`
	RefNum   int    `json:"ref_num"`
	Payload  []byte `json:"payload"` // raw binary payload (no hex encoding)
}

// CardEvent is the unified event type for card state machine transitions.
type CardEvent struct {
	Type       string `json:"type"`     // card.activate, card.dlr_received, card.mo_received
	EventID    string `json:"event_id"` // UUID for idempotency
	CardID     string `json:"card_id"`
	CampaignID string `json:"campaign_id"`

	// For card.activate:
	Step       int `json:"step,omitempty"`
	RetryCount int `json:"retry_count,omitempty"`

	// For card.dlr_received:
	MsgID         string `json:"msg_id,omitempty"`
	SMPPMessageID string `json:"smpp_message_id,omitempty"`
	DLRStatus     string `json:"dlr_status,omitempty"`
	ErrorCode     string `json:"error_code,omitempty"`

	// DeliverReportHex is the SMS-DELIVER-REPORT TPDU the SMSC returned in
	// the receipt (SMPP TLV 0x1400), if any. HasPoR is set when its user data
	// holds a response packet; the PoR then arrives as a card.mo_received
	// event with Transport "deliver_report" and decides the outcome.
	DeliverReportHex string `json:"deliver_report_hex,omitempty"`
	HasPoR           bool   `json:"has_por,omitempty"`

	// For card.mo_received:
	SourceMSISDN string `json:"source_msisdn,omitempty"`
	PayloadHex   string `json:"payload_hex,omitempty"`
	// Transport of the response packet: "mo_sms" (an SMS-SUBMIT from the
	// card) or "deliver_report" (user data of the SMS-DELIVER-REPORT).
	Transport string `json:"transport,omitempty"`

	// For card.response_timeout: MsgID is the MT that got no answer.

	// For card.session_started / card.session_finished (SCP81 admin
	// sessions; MsgID is the trigger MT): SessionOK when every script ran,
	// Retryable when a new trigger may help (TLS or transport trouble),
	// Detail says what happened.
	SessionID string `json:"session_id,omitempty"`
	SessionOK bool   `json:"session_ok,omitempty"`
	Retryable bool   `json:"retryable,omitempty"`
	Detail    string `json:"detail,omitempty"`

	Timestamp time.Time `json:"timestamp"`
}

// Statuses of a card.dlr_received event for a submit without a receipt.
const (
	DLRFailedSubmit        = "FAILED_SUBMIT"         // the SMSC refused the message
	DLRFailedPartialSubmit = "FAILED_PARTIAL_SUBMIT" // it has some parts, not all
	DLRUnansweredSubmit    = "UNANSWERED_SUBMIT"     // it may have the whole message
)

// NotDelivered reports whether a receipt status says for certain that the
// message did not reach the card. DELIVRD says that it did; with any other
// status (UNKNOWN) it may have.
func NotDelivered(status string) bool {
	switch status {
	case "UNDELIV", "EXPIRED", "DELETED", "REJECTD", DLRFailedSubmit, DLRFailedPartialSubmit:
		return true
	}
	return false
}

// CardStateChange represents a card state machine transition.
type CardStateChange struct {
	CampaignID    string    `json:"campaign_id"`
	CardID        string    `json:"card_id"`
	Status        string    `json:"status"`
	CurrentStep   int       `json:"current_step,omitempty"`
	RetryCount    int       `json:"retry_count,omitempty"`
	LastMsgID     string    `json:"last_msg_id,omitempty"`
	LastSMPPID    string    `json:"last_smpp_message_id,omitempty"`
	LastError     string    `json:"last_error,omitempty"`
	LastErrCode   string    `json:"last_error_code,omitempty"`
	Timestamp     time.Time `json:"timestamp"`
	TransitionSeq int64     `json:"transition_seq,omitempty"`
	Counter       int64     `json:"counter,omitempty"`
	MayHaveRun    []string  `json:"may_have_run,omitempty"`
	// PoR that decided this state (written with it), or nil.
	PoR *PoR `json:"por,omitempty"`
}

// PoR is a decoded proof of receipt (ETSI TS 102 225 response packet), as
// stored in message_history.por and returned by the API.
type PoR struct {
	StatusCode       int    `json:"status_code"`
	StatusText       string `json:"status_text"`
	OK               bool   `json:"ok"` // status 00 and the last command ended normally
	Authenticated    bool   `json:"authenticated"`
	TAR              string `json:"tar"`
	Counter          string `json:"counter"`
	CommandsExecuted *int   `json:"commands_executed"` // TS 102 226 response; nil if none
	LastSW           string `json:"last_sw"`
	ResponseDataHex  string `json:"response_data_hex"`
	Transport        string `json:"transport"` // deliver_report | mo_sms
}

// MessageLogAction represents the type of message log operation.
type MessageLogAction struct {
	Action string           `json:"action"` // "create" or "update"
	Log    *MessageLogEntry `json:"log,omitempty"`
	// For updates:
	ID      string                 `json:"id,omitempty"`
	Updates map[string]interface{} `json:"updates,omitempty"`
}

// MessageLogEntry is the representation of a message log row.
type MessageLogEntry struct {
	ID             string    `json:"id"`
	CampaignID     string    `json:"campaign_id,omitempty"`
	CardID         string    `json:"card_id"`
	Direction      string    `json:"direction"`
	CreatedAt      time.Time `json:"created_at,omitempty"`
	UpdatedAt      time.Time `json:"updated_at,omitempty"`
	RawPayload     []byte    `json:"raw_payload"`               // raw binary (no base64)
	SecuredPayload []byte    `json:"secured_payload,omitempty"` // raw binary (no base64)
	CounterHex     string    `json:"counter_hex,omitempty"`
	Status         string    `json:"status"`
	SMPPMessageID  string    `json:"smpp_message_id,omitempty"`
	MSISDN         string    `json:"msisdn,omitempty"`
	MTID           string    `json:"mt_id,omitempty"`     // MO: the MT it answers
	Transport      string    `json:"transport,omitempty"` // MO: deliver_report | mo_sms
	DeliverReport  []byte    `json:"deliver_report,omitempty"`
	PoR            *PoR      `json:"por,omitempty"`
	ErrorCode      string    `json:"error_code,omitempty"`
}
