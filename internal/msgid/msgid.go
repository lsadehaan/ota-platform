// Package msgid makes message ids. They are UUIDv7: the first 48 bits are the
// time the message was made, in milliseconds. That time is the partition
// column (sent_at) of message_events, so an id alone says which chunk holds
// its message. The database has the same function, message_time(id).
package msgid

import (
	"time"

	"github.com/google/uuid"
)

// New returns the id of a message made now.
func New() string { return uuid.Must(uuid.NewV7()).String() }

// Time is the time in the id. For an id that is no UUIDv7 it is meaningless:
// no message is found under it.
func Time(id uuid.UUID) time.Time {
	var ms int64
	for _, b := range id[:6] {
		ms = ms<<8 | int64(b)
	}
	return time.UnixMilli(ms).UTC()
}
