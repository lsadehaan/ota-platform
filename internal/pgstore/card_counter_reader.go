package pgstore

import (
	"context"
	"fmt"

	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"ota-platform/internal/store"
)

// CardCounterReader implements controlplane.CounterReader backed by Postgres
// (table card_counters). Card keys are in internal/keystore.
type CardCounterReader struct {
	db     *gorm.DB
	logger *zap.Logger
}

// NewCardCounterReader creates the Postgres counter reader.
func NewCardCounterReader(database *gorm.DB, logger *zap.Logger) *CardCounterReader {
	return &CardCounterReader{db: database, logger: logger}
}

// GetCountersByCard returns all counter records for a given card.
func (s *CardCounterReader) GetCountersByCard(ctx context.Context, cardID string) ([]store.CardCounterRecord, error) {
	id, err := uuid.Parse(cardID)
	if err != nil {
		return nil, fmt.Errorf("parse card_id %s: %w", cardID, err)
	}

	type counterRow struct {
		CardID        uuid.UUID `gorm:"column:card_id"`
		ApplicationID uuid.UUID `gorm:"column:application_id"`
		CounterValue  int64     `gorm:"column:counter_value"`
	}

	var rows []counterRow
	if err := s.db.WithContext(ctx).
		Table("card_counters").
		Where("card_id = ?", id).
		Find(&rows).Error; err != nil {
		return nil, fmt.Errorf("get counters by card: %w", err)
	}

	out := make([]store.CardCounterRecord, 0, len(rows))
	for _, r := range rows {
		out = append(out, store.CardCounterRecord{
			CardID:        r.CardID.String(),
			ApplicationID: r.ApplicationID.String(),
			CounterValue:  r.CounterValue,
		})
	}
	return out, nil
}
