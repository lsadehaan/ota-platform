package pipeline

import (
	"errors"
	"slices"
	"time"
)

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
	// Taken, when set, is told whether this engine owns the card and has the
	// event in hand. It needs room for one answer.
	Taken chan<- bool `json:"-"`

	// Held is set on a card.activate that waited for the link or the send
	// window, past the place it had in the sending rate.
	Held bool `json:"held,omitempty"`

	Type       string `json:"type"`     // card.activate, card.dlr_received, card.mo_received, card.stored_answer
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
	// MAPError is the MAP error of the receipt's network_error_code (SMPP
	// TLV 0x0423, network type GSM), 0 if it has none.
	MAPError int `json:"map_error,omitempty"`
	// Backpressure is set when the submit failed with back-pressure
	// (ESME_RTHROTTLED, ESME_RMSGQFUL or ESME_RSYSERR, or no place in the window
	// for a long time): no stage outcome was counted for it.
	Backpressure bool `json:"backpressure,omitempty"`
	// NoLink is set when the submit failed because there was no link to the
	// SMSC: the SMS did not leave, and no stage outcome was counted for it.
	NoLink bool `json:"no_link,omitempty"`

	// DeliverReportHex is the SMS-DELIVER-REPORT TPDU the SMSC returned in
	// the receipt (SMPP TLV 0x1400), if any. HasPoR is set when its user data
	// holds a response packet; the PoR then arrives as a card.mo_received
	// event with Transport "deliver_report" and decides the outcome.
	DeliverReportHex string `json:"deliver_report_hex,omitempty"`
	HasPoR           bool   `json:"has_por,omitempty"`
	// ServingNode is the global title of the serving MSC/VLR that the SMSC
	// learned for the delivery (SMPP TLV 0x1402), digits only, or "".
	ServingNode string `json:"serving_node,omitempty"`

	// For card.response_timeout: what the card waited for when its time was up.
	Awaiting string `json:"awaiting,omitempty"`

	// For card.mo_received:
	SourceMSISDN string `json:"source_msisdn,omitempty"`
	PayloadHex   string `json:"payload_hex,omitempty"`
	// Transport of the response packet: "mo_sms" (an SMS-SUBMIT from the
	// card) or "deliver_report" (user data of the SMS-DELIVER-REPORT).
	Transport string `json:"transport,omitempty"`

	// Stored: the event comes from the message log. An earlier engine stored it
	// there and died before it stored what became of the card. It is not logged
	// again, and ErrorCode is the whole text that was stored with it.
	Stored bool `json:"stored,omitempty"`
	// PoR of a card.stored_answer, nil if the answer could not be decoded.
	PoR *PoR `json:"por,omitempty"`
	// KVN of a card.stored_answer: the key set that secured the command, 0 if
	// the message log does not have it.
	KVN byte `json:"kvn,omitempty"`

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
func NotDelivered(status string) bool { return slices.Contains(NotDeliveredStatuses, status) }

// NotDeliveredStatuses are the receipt statuses of NotDelivered.
var NotDeliveredStatuses = []string{"UNDELIV", "EXPIRED", "DELETED", "REJECTD", DLRFailedSubmit, DLRFailedPartialSubmit}

// CardStateChange represents a card state machine transition.
type CardStateChange struct {
	CampaignID    string    `json:"campaign_id"`
	CardID        string    `json:"card_id"`
	Status        string    `json:"status"`
	CurrentStep   int       `json:"current_step,omitempty"`
	RetryCount    int       `json:"retry_count,omitempty"`
	LastMsgID     string    `json:"last_msg_id,omitempty"`
	LastError     string    `json:"last_error,omitempty"`
	LastErrCode   string    `json:"last_error_code,omitempty"`
	Timestamp     time.Time `json:"timestamp"`
	TransitionSeq int64     `json:"transition_seq,omitempty"`
	Counter       int64     `json:"counter,omitempty"`
	MayHaveRun    []string  `json:"may_have_run,omitempty"`
	// PoR that decided this state (written with it), or nil.
	PoR *PoR `json:"por,omitempty"`
	// Was is the status this one replaces, "" for a card's first.
	Was string `json:"was,omitempty"`
	// Stored, when set, is called once the change is committed.
	Stored func() `json:"-"`
	// Done, when set, gets the outcome once the change is committed (or
	// could not be): the writer flushes at once for it.
	Done chan<- error `json:"-"`
}

// ErrCampaignEnded answers a change that was not stored because its campaign
// was aborted.
var ErrCampaignEnded = errors.New("the campaign was aborted")

// PoR is a decoded proof of receipt (ETSI TS 102 225 response packet), as
// stored with its message and returned by the API.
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

// Events of a message (message_events.event). Each happens at most once to a
// message, EventAccepted and EventPartReceipt once per part.
const (
	EventMade        int16 = 0 // the MT was made, or the MO received
	EventAccepted    int16 = 1 // the SMSC accepted a part
	EventPartReceipt int16 = 2 // receipt of one part of a long message
	EventReceipt     int16 = 3 // the outcome of the delivery, from the receipts
	EventAnswer      int16 = 4 // the card answered
	EventTimeout     int16 = 5 // nothing came in time
	EventNotSent     int16 = 6 // the engine could not hand the message over
)

// MessageEvent is one row of the message log. Rows are only ever added; a
// message is what its events say together. A field left empty says nothing
// (Error: nil).
type MessageEvent struct {
	MessageID  string // UUIDv7 (msgid.New)
	CardID     string
	CampaignID string
	Event      int16
	Part       int16     // EventAccepted, EventPartReceipt: from 1
	At         time.Time // when it happened

	// EventMade:
	Direction      string // MT or MO
	MSISDN         string
	CounterHex     string
	RawPayload     []byte
	SecuredPayload []byte
	MTID           string // MO: the MT it answers
	Transport      string // MO: deliver_report or mo_sms

	Status        string
	Error         *string // "" clears an earlier one
	SMPPMessageID string  // EventAccepted
	Parts         int16   // EventAccepted: SMS of the message
	DLRStatus     string
	DeliverReport []byte
	ServingNode   string
	MOID          string // EventAnswer: the MO with it
	PoR           *PoR

	// Stored, when set, is called once the change is committed.
	Stored func() `json:"-"`
	// Done, when set, gets the outcome once the event is committed (or could
	// not be): the writer flushes at once for it.
	Done chan<- error
}
