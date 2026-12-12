// Package geo keeps the campaign globe: where each SIM of a campaign is, the
// running totals per map cell and outcome, the search for local issues, and
// the campaign simulator. See docs/campaign-globe.md.
package geo

import (
	"encoding/json"
	"strings"
)

// Outcome is what a campaign did on one SIM so far, as the globe shows it.
type Outcome int16

// The outcomes, in the order of every count array in the API.
const (
	NotStarted   Outcome = iota // pending or queued
	Waiting                     // sent, waiting for the receipt or the card's answer
	Done                        // completed
	NotDelivered                // the network could not deliver the SMS to the phone
	Refused                     // the card answered and refused the command (PoR not OK)
	NoReply                     // no receipt or no answer in time: the command may have run
	OtherFailed                 // failed before or at the SMSC (refused submit, keys, size)
	Skipped                     // the campaign was aborted before this SIM finished
	NumOutcomes
)

// Names are the API names of the outcomes, by value.
var Names = [NumOutcomes]string{
	"not_started", "waiting", "done", "not_delivered", "refused", "no_reply", "other_failed", "skipped",
}

func (o Outcome) String() string {
	if o < 0 || o >= NumOutcomes {
		return "invalid"
	}
	return Names[o]
}

// ParseOutcome returns the outcome with the API name s.
func ParseOutcome(s string) (Outcome, bool) {
	for i, n := range Names {
		if n == s {
			return Outcome(i), true
		}
	}
	return 0, false
}

// Failures are the outcomes the search for local issues looks at, worst first:
// a cell with several problems takes the colour of the first one listed.
var Failures = []Outcome{Refused, NoReply, NotDelivered, OtherFailed}

// IsFailure reports whether o is one of Failures.
func (o Outcome) IsFailure() bool {
	return o == Refused || o == NoReply || o == NotDelivered || o == OtherFailed
}

// IsSettled reports whether the SIM has a final result that counts for the
// failure rates (done or failed; skipped SIMs do not count).
func (o Outcome) IsSettled() bool { return o == Done || o.IsFailure() }

// Counts holds one number per outcome.
type Counts [NumOutcomes]int64

// Add adds o to c.
func (c *Counts) Add(o Counts) {
	for i := range c {
		c[i] += o[i]
	}
}

// Total is the number of SIMs.
func (c Counts) Total() int64 {
	var n int64
	for _, v := range c {
		n += v
	}
	return n
}

// Settled is the number of SIMs with a final result (done or failed).
func (c Counts) Settled() int64 {
	return c[Done] + c[NotDelivered] + c[Refused] + c[NoReply] + c[OtherFailed]
}

// IsZero reports whether every count is zero.
func (c Counts) IsZero() bool { return c == Counts{} }

// Classify maps a card's state in a campaign (card_execution_states) to its
// outcome. por is the decoded PoR stored with the state (JSON) or empty.
//
// The failure kinds come from the engine's own texts for last_error (package
// executor), which a test pins.
func Classify(status, lastError string, por []byte) Outcome {
	switch status {
	case "pending", "activating", "queued":
		return NotStarted
	case "in_progress", "awaiting_dlr", "awaiting_mo", "awaiting_por", "awaiting_session", "in_session":
		return Waiting
	case "completed":
		return Done
	case "skipped":
		return Skipped
	case "unknown":
		return NoReply
	case "failed":
		if porRefused(por) {
			return Refused
		}
		switch {
		case strings.HasPrefix(lastError, "not delivered"):
			return NotDelivered
		case strings.HasPrefix(lastError, "no delivery report within"),
			strings.HasPrefix(lastError, "no proof of receipt from the card within"),
			strings.HasPrefix(lastError, "the card did not open an admin session within"),
			strings.HasPrefix(lastError, "the network does not know whether the message was delivered"):
			return NoReply
		}
		return OtherFailed
	}
	return NotStarted
}

// porRefused reports whether a stored PoR says that the card did not run the
// command as asked.
func porRefused(por []byte) bool {
	if len(por) == 0 || string(por) == "null" {
		return false
	}
	var p struct {
		OK bool `json:"ok"`
	}
	if err := json.Unmarshal(por, &p); err != nil {
		return false
	}
	return !p.OK
}

// porResponseData returns the response data of a stored PoR (hex), or "".
func porResponseData(por []byte) string {
	if len(por) == 0 {
		return ""
	}
	var p struct {
		ResponseDataHex string `json:"response_data_hex"`
	}
	if err := json.Unmarshal(por, &p); err != nil {
		return ""
	}
	return p.ResponseDataHex
}
