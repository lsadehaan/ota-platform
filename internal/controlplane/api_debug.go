package controlplane

import (
	"context"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"ota-platform/internal/db"
	"ota-platform/internal/store"
)

func (a *API) getDebugCard(c *gin.Context) {
	id, err := pathUUID(c, "id")
	if err != nil {
		a.fail(c, err)
		return
	}
	ctx := c.Request.Context()
	card, err := a.cardView(ctx, id)
	if err != nil {
		a.fail(c, err)
		return
	}
	var counters []store.CardCounterRecord
	if a.counterRead != nil {
		if counters, err = a.counterRead.GetCountersByCard(ctx, id.String()); err != nil {
			a.fail(c, err)
			return
		}
	}
	state, err := a.query.GetCardState(ctx, id)
	if err != nil {
		a.fail(c, err)
		return
	}
	var targets []db.CampaignTarget
	if err := a.db.WithContext(ctx).Where("card_id = ?", id).Order("created_at DESC").Limit(20).Find(&targets).Error; err != nil {
		a.fail(c, err)
		return
	}
	campaigns := make([]uuid.UUID, 0, len(targets))
	for _, t := range targets {
		campaigns = append(campaigns, t.CampaignID)
	}
	single(c, http.StatusOK, gin.H{"card": card, "counters": counters, "execution_state": state, "campaign_ids": campaigns})
}

func (a *API) getDebugCampaign(c *gin.Context) {
	id, err := pathUUID(c, "id")
	if err != nil {
		a.fail(c, err)
		return
	}
	ctx := c.Request.Context()
	v, err := a.campaignDetail(ctx, id)
	if err != nil {
		a.fail(c, err)
		return
	}
	var targets int64
	if err := a.db.WithContext(ctx).Model(&db.CampaignTarget{}).Where("campaign_id = ?", id).Count(&targets).Error; err != nil {
		a.fail(c, err)
		return
	}
	single(c, http.StatusOK, gin.H{"campaign": v, "target_count": targets, "in_memory": a.campaignWork(ctx, id)})
}

// campaignWork is what the engines have in memory for the campaign, or nil.
func (a *API) campaignWork(ctx context.Context, id uuid.UUID) *store.CampaignWork {
	for _, w := range a.state(ctx).Work {
		if w.CampaignID == id.String() {
			return &w
		}
	}
	return nil
}

// getDebugQueues adds up what the engines have in memory.
func (a *API) getDebugQueues(c *gin.Context) {
	st := a.state(c.Request.Context())
	single(c, http.StatusOK, gin.H{"campaigns": st.Work, "channel_depths": st.ChannelDepths, "engines": a.engineViews()})
}

// getDebugStuck lists running campaigns whose cards are all done (the engine
// does not close one whose totals are wrong, see its log).
func (a *API) getDebugStuck(c *gin.Context) {
	ctx := c.Request.Context()
	var finished []struct {
		ID   uuid.UUID `json:"campaign_id"`
		Name string    `json:"name"`
	}
	if err := a.db.WithContext(ctx).Raw(`
		SELECT c.id, c.name FROM campaigns c JOIN campaign_stats s ON s.campaign_id = c.id
		WHERE c.status = 'running' AND s.total > 0 AND s.pending + s.queued + s.in_progress = 0`).Scan(&finished).Error; err != nil {
		a.fail(c, err)
		return
	}
	single(c, http.StatusOK, gin.H{"finished_running_campaigns": finished})
}
