// Package execstate holds the card and campaign state shared by the
// executor, the control plane, the transport and the Postgres stores.
package execstate

import (
	"errors"
	"time"
)

// ErrCacheMiss is returned by a cache lookup that finds no entry.
var ErrCacheMiss = errors.New("cache miss")

// CardState represents the current processing state of a card within a campaign.
type CardState struct {
	CampaignID    string `json:"campaign_id"`
	CurrentStep   int    `json:"current_step"`
	Status        string `json:"status"` // pending, queued, awaiting_dlr, awaiting_por, completed, failed, unknown
	RetryCount    int    `json:"retry_count"`
	LastMsgID     string `json:"last_msg_id"`
	LastEventID   string `json:"last_event_id"`
	TransitionSeq int64  `json:"transition_seq"` // monotonic per card; orders the card's state rows
	// Counter is the CNTR of the current step's command packet (0: not built
	// yet). A resend of the step uses it again.
	Counter int64 `json:"counter"`
	// MayHaveRun: the messages of earlier attempts of the current step that may
	// have reached the card, although nothing confirmed it. Copy on change.
	MayHaveRun []string `json:"may_have_run"`
}

// IsFinalStatus reports whether a card with this status is done in its campaign.
func IsFinalStatus(status string) bool {
	switch status {
	case "completed", "failed", "unknown", "skipped":
		return true
	}
	return false
}

// WaitsForAnswer reports whether a card with this status waits for the answer to
// what it was sent.
func WaitsForAnswer(status string) bool {
	switch status {
	case "awaiting_dlr", "awaiting_por", "awaiting_session", "in_session":
		return true
	}
	return false
}

// CampaignCommandCache holds a single command within a campaign, including
// the security profile fields from the associated Application. The key set
// is the card's own (cards.kvn).
type CampaignCommandCache struct {
	Sequence       int    `json:"sequence"`
	ApplicationID  string `json:"application_id"`
	Script         []byte `json:"script"`
	ExpectResponse bool   `json:"expect_response"`
	TAR            []byte `json:"tar"`
	KIcAlgo        string `json:"kic_algo"`
	KIcMode        string `json:"kic_mode"`
	KIdAlgo        string `json:"kid_algo"`
	KIdMode        string `json:"kid_mode"`
	CertMode       string `json:"cert_mode"`
	Ciphered       bool   `json:"ciphered"`
	CounterMode    string `json:"counter_mode"`
	PORMode        string `json:"por_mode"`
	PORProtocol    string `json:"por_protocol"`
	PORCiphered    bool   `json:"por_ciphered"`
	PORCertMode    string `json:"por_cert_mode"`
	// Check: a step the engine adds to key_rotation and key_check campaigns
	// that sends a harmless command to learn which key set the card has:
	// CheckNew with its pending set, CheckCurrent with its own set.
	Check string `json:"check,omitempty"`
}

// Key check steps (CampaignCommandCache.Check).
const (
	CheckNew     = "new"
	CheckCurrent = "current"
)

// CampaignParams holds the campaign-level parameters needed during card processing.
type CampaignParams struct {
	MaxConcatOverride *int `json:"max_concat_override,omitempty"`
	ThrottleSMSPerSec *int `json:"throttle_sms_per_sec,omitempty"`
	MaxRetries        int  `json:"max_retries"`
	// CampaignType is the campaign's type; "scp81" campaigns send a trigger
	// built per card by the SCP81 hook.
	CampaignType string `json:"campaign_type,omitempty"`
	// ToKVN: the new key set of a "key_rotation" campaign, whose PUT KEY is
	// built per card.
	ToKVN int `json:"to_kvn,omitempty"`
}

// MessageLife is how long after a message was made a receipt or an answer may
// still belong to it.
const MessageLife = 7 * 24 * time.Hour

// SMPPMapping says which part of which message an SMSC message id is.
type SMPPMapping struct {
	MsgID      string
	CampaignID string
	CardID     string
	Part       int // from 1
	Parts      int // SMS of the message
}

// PartReceipt is the receipt of one part of a message.
type PartReceipt struct {
	Part      int
	Status    string
	ErrorCode string
}
