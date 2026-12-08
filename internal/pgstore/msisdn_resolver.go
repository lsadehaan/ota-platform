package pgstore

import (
	"context"
	"errors"
	"fmt"

	"gorm.io/gorm"

	"ota-platform/internal/db"
)

// MSISDNResolver maps an MO's source address to the card registered with it.
type MSISDNResolver struct {
	db *gorm.DB
}

// NewMSISDNResolver creates a resolver backed by the cards table.
func NewMSISDNResolver(database *gorm.DB) *MSISDNResolver {
	return &MSISDNResolver{db: database}
}

// LookupCardByMSISDN returns the card ID for msisdn, or "" if none.
func (r *MSISDNResolver) LookupCardByMSISDN(ctx context.Context, msisdn string) (string, error) {
	var card db.Card
	err := r.db.WithContext(ctx).Select("id").Where("msisdn = ?", msisdn).First(&card).Error
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return "", nil
		}
		return "", fmt.Errorf("lookup card by msisdn: %w", err)
	}
	return card.ID.String(), nil
}
