package controlplane

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"

	"ota-platform/internal/db"
	"ota-platform/internal/keyrotation"
)

// Key rotation: a campaign that changes the SCP80 key set of its cards with
// PUT KEY (internal/keyrotation). Only key custodians and admins create one,
// since it creates or uses key material; the campaign then runs like any
// other, and the engine setting start_approval=key_changes asks a second
// person to approve it.

// keyRotationRequest: POST /key-rotations. The campaign fields (name, cards,
// schedule, send window, throttle, start) are those of POST /campaigns;
// application_id is the application whose key set changes.
type keyRotationRequest struct {
	Name              string   `json:"name"`
	ApplicationID     *string  `json:"application_id"`
	FromKVN           int      `json:"from_kvn"`
	ToKVN             int      `json:"to_kvn"`
	NewKeys           string   `json:"new_keys"`
	CardIDs           []string `json:"card_ids"`
	CardGroupID       *string  `json:"card_group_id"`
	ProfileIDs        []string `json:"profile_ids"`
	MaxAttempts       *int     `json:"max_attempts"`
	ThrottleSMSPerSec *int     `json:"throttle_sms_per_sec"`
	createCampaignTiming
}

func (a *API) createKeyRotation(c *gin.Context) {
	var req keyRotationRequest
	if err := bindJSON(c, &req); err != nil {
		a.fail(c, err)
		return
	}
	p := keyrotation.Params{FromKVN: req.FromKVN, ToKVN: req.ToKVN, NewKeys: req.NewKeys}
	if p.NewKeys == "" {
		p.NewKeys = keyrotation.KeysGenerated
	}
	if err := p.Check(); err != nil {
		a.fail(c, errInvalid("%s.", err.Error()))
		return
	}
	a.saveCampaign(c, createCampaignRequest{
		Name: req.Name, ApplicationID: req.ApplicationID, CardIDs: req.CardIDs, CardGroupID: req.CardGroupID,
		ProfileIDs: req.ProfileIDs, MaxAttempts: req.MaxAttempts, ThrottleSMSPerSec: req.ThrottleSMSPerSec,
		createCampaignTiming: req.createCampaignTiming, keyRotation: &p,
	})
}

// keyRotationCampaign fills in a key rotation campaign: one command to the
// application, whose PUT KEY the engine builds per card.
func (a *API) keyRotationCampaign(ctx context.Context, camp *db.Campaign, req createCampaignRequest) ([]db.CampaignCommand, db.Application, error) {
	p := *req.keyRotation
	if req.ApplicationID == nil || *req.ApplicationID == "" {
		return nil, db.Application{}, errInvalid("application_id is required: the application whose key set changes.")
	}
	app, err := a.loadApplicationByID(ctx, *req.ApplicationID)
	if err != nil {
		return nil, app, err
	}
	// The card's answer carries the check values that confirm the new keys.
	if app.PORMode != "REPLY_ALWAYS" {
		return nil, app, errInvalid("Application %s answers %s; a key rotation needs por_mode REPLY_ALWAYS to confirm the new keys.", app.Name, app.PORMode)
	}
	if !app.Ciphered {
		return nil, app, errInvalid("Application %s does not cipher its commands; a key rotation needs a ciphered application.", app.Name)
	}
	if int(app.KIcKeysetID) != p.FromKVN || int(app.KIdKeysetID) != p.FromKVN {
		return nil, app, errInvalid("Application %s uses key sets %02X/%02X; from_kvn must be the key set the application uses now.",
			app.Name, app.KIcKeysetID, app.KIdKeysetID)
	}
	raw, err := json.Marshal(p)
	if err != nil {
		return nil, app, err
	}
	tid := keyrotation.CampaignType
	camp.CampaignType, camp.TemplateID, camp.TemplateParams, camp.Summary = keyrotation.CampaignType, &tid, raw, p.Summary()
	return []db.CampaignCommand{{ID: uuid.New(), Sequence: 1, ApplicationID: app.ID, Script: []byte{}, ExpectResponse: true}}, app, nil
}

// prepareKeyRotation checks the target cards' keys and, for generated keys,
// makes each card's new key set.
func (a *API) prepareKeyRotation(ctx context.Context, tx *gorm.DB, campaignID uuid.UUID, p keyrotation.Params) error {
	n, err := keyrotation.New(a.keys, tx).Prepare(ctx, tx, campaignID, p)
	var ce *keyrotation.CardError
	if errors.As(err, &ce) {
		return newError(http.StatusUnprocessableEntity, "%s", ce.Error())
	}
	if err != nil {
		return err
	}
	if n == 0 {
		return errInvalid("The key rotation has no cards.")
	}
	return nil
}
