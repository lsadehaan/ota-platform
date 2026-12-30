package pgstore

import (
	"context"
	"fmt"
	"time"

	"gorm.io/gorm"

	"ota-platform/internal/executor"
)

// LeaseStore keeps, per card, the campaign that currently exchanges with it
// (table card_leases). A card runs one campaign at a time: the others wait
// with their card in status "queued" and go in campaign start order.
//
// A lease is taken when a campaign sends to the card and released when the
// card reaches a final state in that campaign. A lease whose campaign no
// longer works on the card (aborted, finished, paused before sending, or the
// card is already final there) is stale and is taken over.
type LeaseStore struct {
	db *gorm.DB
}

// NewLeaseStore creates a LeaseStore.
func NewLeaseStore(database *gorm.DB) *LeaseStore {
	return &LeaseStore{db: database}
}

var _ executor.LeaseStore = (*LeaseStore)(nil)

// holderActiveSQL is true when the lease's campaign still works on the card:
// running with the card pending or waiting for an answer, or paused with an
// answer still due.
// It takes the lower bound of unfinishedSince.
const holderActiveSQL = `EXISTS (
	SELECT 1 FROM campaigns c
	CROSS JOIN LATERAL campaign_cards(c.id, ?) l
	WHERE c.id = card_leases.campaign_id AND l.card_group = card_group(card_leases.card_id) AND l.card_id = card_leases.card_id
	  AND ((c.status = 'running' AND l.status IN ('pending', 'awaiting_dlr', 'awaiting_por', 'awaiting_session', 'in_session'))
	    OR (c.status = 'paused' AND l.status IN ('awaiting_dlr', 'awaiting_por', 'awaiting_session', 'in_session'))))`

// Acquire makes campaignID the owner of the card when the card is free,
// already owned by campaignID, or owned by a stale lease, and no running
// campaign that started earlier still has the card waiting (start order).
// Otherwise it returns false and the campaign the card is kept for.
func (s *LeaseStore) Acquire(ctx context.Context, cardID, campaignID string) (bool, string, error) {
	holder, err := s.Holder(ctx, cardID)
	if err != nil {
		return false, "", err
	}
	since, err := unfinishedSince(ctx, s.db)
	if err != nil {
		return false, "", err
	}
	if holder != campaignID {
		var earlier []string
		if err := s.db.WithContext(ctx).Raw(`
			SELECT c.id::text
			FROM campaigns me
			JOIN campaigns c ON c.id <> me.id
			CROSS JOIN LATERAL campaign_cards(c.id, ?) l
			WHERE l.card_group = card_group(?) AND l.card_id = ? AND me.id = ?
			  AND c.status = 'running' AND l.status IN ('pending', 'queued')
			  AND (COALESCE(c.started_at, c.created_at), c.created_at, c.id)
			    < (COALESCE(me.started_at, me.created_at), me.created_at, me.id)
			ORDER BY COALESCE(c.started_at, c.created_at), c.created_at
			LIMIT 1`, since, cardID, cardID, campaignID).Scan(&earlier).Error; err != nil {
			return false, "", fmt.Errorf("earlier campaigns for card: %w", err)
		}
		if len(earlier) > 0 {
			return false, earlier[0], nil
		}
	}
	var owner []string
	err = s.db.WithContext(ctx).Raw(`
		INSERT INTO card_leases (card_id, campaign_id, acquired_at) VALUES (?, ?, now())
		ON CONFLICT (card_id) DO UPDATE
		   SET campaign_id = EXCLUDED.campaign_id,
		       acquired_at = CASE WHEN card_leases.campaign_id = EXCLUDED.campaign_id
		                          THEN card_leases.acquired_at ELSE now() END
		 WHERE card_leases.campaign_id = EXCLUDED.campaign_id OR NOT `+holderActiveSQL+`
		RETURNING campaign_id::text`, cardID, campaignID, since).Scan(&owner).Error
	if err != nil {
		return false, "", fmt.Errorf("acquire card lease: %w", err)
	}
	if len(owner) == 1 {
		return true, campaignID, nil
	}
	holder, err = s.Holder(ctx, cardID)
	if err != nil {
		return false, "", err
	}
	if holder == "" {
		// Released between the two statements: try once more.
		return s.Acquire(ctx, cardID, campaignID)
	}
	return false, holder, nil
}

// Release drops the card's lease if campaignID holds it.
func (s *LeaseStore) Release(ctx context.Context, cardID, campaignID string) error {
	if err := s.db.WithContext(ctx).Exec(
		`DELETE FROM card_leases WHERE card_id = ? AND campaign_id = ?`, cardID, campaignID).Error; err != nil {
		return fmt.Errorf("release card lease: %w", err)
	}
	return nil
}

// Holder returns the campaign holding the card's lease, or "".
func (s *LeaseStore) Holder(ctx context.Context, cardID string) (string, error) {
	var ids []string
	if err := s.db.WithContext(ctx).Raw(
		`SELECT campaign_id::text FROM card_leases WHERE card_id = ?`, cardID).Scan(&ids).Error; err != nil {
		return "", fmt.Errorf("card lease holder: %w", err)
	}
	if len(ids) == 0 {
		return "", nil
	}
	return ids[0], nil
}

// NextQueued returns the card's waiting campaign that started first, or nil.
func (s *LeaseStore) NextQueued(ctx context.Context, cardID string) (*executor.QueuedCard, error) {
	since, err := unfinishedSince(ctx, s.db)
	if err != nil {
		return nil, err
	}
	var rows []executor.QueuedCard
	err = s.db.WithContext(ctx).Raw(`
		SELECT l.campaign_id::text AS campaign_id, l.card_id::text AS card_id,
		       l.current_step AS step, l.retry_count AS retry_count
		FROM campaigns c CROSS JOIN LATERAL campaign_cards(c.id, ?) l
		WHERE l.card_group = card_group(?) AND l.card_id = ? AND l.status = 'queued' AND c.status = 'running'
		ORDER BY c.started_at NULLS LAST, c.created_at
		LIMIT 1`, since, cardID, cardID).Scan(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("next queued campaign: %w", err)
	}
	if len(rows) == 0 {
		return nil, nil
	}
	return &rows[0], nil
}

// ReadyQueued returns, per card, the first waiting campaign whose card is now
// free or held by a stale lease. It catches wake-ups that were missed (a
// crash between release and wake-up, an aborted holder).
func (s *LeaseStore) ReadyQueued(ctx context.Context) ([]executor.QueuedCard, error) {
	since, err := unfinishedSince(ctx, s.db)
	if err != nil {
		return nil, err
	}
	var rows []executor.QueuedCard
	err = s.db.WithContext(ctx).Raw(`
		SELECT DISTINCT ON (l.card_id)
		       l.campaign_id::text AS campaign_id, l.card_id::text AS card_id,
		       l.current_step AS step, l.retry_count AS retry_count
		FROM campaigns c CROSS JOIN LATERAL campaign_cards(c.id, ?) l
		WHERE c.status = 'running'
		  AND l.status = 'queued'
		  AND NOT EXISTS (SELECT 1 FROM card_leases WHERE card_leases.card_id = l.card_id
		                  AND (card_leases.campaign_id = l.campaign_id OR `+holderActiveSQL+`))
		ORDER BY l.card_id, c.started_at NULLS LAST, c.created_at`, since, since).Scan(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("ready queued cards: %w", err)
	}
	return rows, nil
}

// Overdue returns cards that have waited longer than timeout for a delivery
// report or a proof of receipt, in running or paused campaigns.
func (s *LeaseStore) Overdue(ctx context.Context, timeout time.Duration) ([]executor.OverdueCard, error) {
	since, err := unfinishedSince(ctx, s.db)
	if err != nil {
		return nil, err
	}
	var rows []executor.OverdueCard
	err = s.db.WithContext(ctx).Raw(`
		SELECT l.campaign_id::text AS campaign_id, l.card_id::text AS card_id,
		       COALESCE(l.last_msg_id::text, '') AS msg_id, l.status AS status
		FROM campaigns c CROSS JOIN LATERAL campaign_cards(c.id, ?) l
		WHERE c.status IN ('running', 'paused')
		  AND l.status IN ('awaiting_dlr', 'awaiting_por', 'awaiting_session', 'in_session')
		  AND l.updated_at < ?`, since, time.Now().Add(-timeout)).Scan(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("overdue cards: %w", err)
	}
	return rows, nil
}
