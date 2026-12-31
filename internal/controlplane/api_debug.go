package controlplane

import (
	"net/http"
	"time"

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
	var shards []struct {
		Status string `json:"status"`
		Count  int64  `json:"count"`
	}
	if err := a.db.WithContext(ctx).Model(&db.CampaignShard{}).Select("status, count(*) AS count").
		Where("campaign_id = ?", id).Group("status").Scan(&shards).Error; err != nil {
		a.fail(c, err)
		return
	}
	var targets, leases int64
	if err := a.db.WithContext(ctx).Model(&db.CampaignTarget{}).Where("campaign_id = ?", id).Count(&targets).Error; err != nil {
		a.fail(c, err)
		return
	}
	if err := a.db.WithContext(ctx).Model(&db.CardLease{}).Where("campaign_id = ?", id).Count(&leases).Error; err != nil {
		a.fail(c, err)
		return
	}
	single(c, http.StatusOK, gin.H{"campaign": v, "target_count": targets, "lease_count": leases, "shards": shards})
}

func (a *API) getDebugQueues(c *gin.Context) {
	var shards []struct {
		CampaignID uuid.UUID  `json:"campaign_id"`
		Status     string     `json:"status"`
		Count      int64      `json:"count"`
		Oldest     *time.Time `json:"oldest"`
	}
	if err := a.db.WithContext(c.Request.Context()).Model(&db.CampaignShard{}).
		Select("campaign_id, status, count(*) AS count, min(created_at) AS oldest").
		Where("status <> ?", "published").Group("campaign_id, status").Scan(&shards).Error; err != nil {
		a.fail(c, err)
		return
	}
	out := gin.H{"shards": shards}
	if a.channelStats != nil {
		out["channel_depths"] = a.channelStats.ChannelDepths()
	}
	single(c, http.StatusOK, out)
}

// getDebugStuck lists running campaigns whose cards are all done (the engine
// does not close one whose totals are wrong, see its log) and shards
// that have waited more than five minutes.
func (a *API) getDebugStuck(c *gin.Context) {
	ctx := c.Request.Context()
	cutoff := time.Now().UTC().Add(-5 * time.Minute)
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
	var stale []db.CampaignShard
	if err := a.db.WithContext(ctx).Omit("Items").
		Where("(status = 'publishing' AND updated_at < ?) OR (status = 'pending' AND created_at < ?)", cutoff, cutoff).
		Order("created_at").Limit(100).Find(&stale).Error; err != nil {
		a.fail(c, err)
		return
	}
	single(c, http.StatusOK, gin.H{"finished_running_campaigns": finished, "stale_shards": stale})
}
