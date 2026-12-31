// Package cardgroup divides the cards into a fixed number of groups. Rows of
// a card's campaigns carry its group, and an engine owns whole groups. The
// database has the same function, card_group(id). The division is fixed for
// the life of a database.
package cardgroup

import "github.com/google/uuid"

// Count is the number of groups.
const Count = 256

// Of returns the group of a card, 0 to Count-1. Any byte of a random UUIDv4
// would do; the XOR also spreads ids that count up or begin with a time.
func Of(card uuid.UUID) int16 { return int16(card[0] ^ card[15]) }
