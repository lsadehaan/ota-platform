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
// PUT KEY (internal/keyrotation). Each card moves from its own key set
// (cards.kvn) to the new one as soon as it confirms the new keys; an unknown
// outcome is checked before anything changes. Only key custodians and admins
// create one, since it creates or uses key material; the campaign then runs
// like any other, and the engine setting start_approval=key_changes asks a
// second person to approve it.
//
// Key check: POST /cards/:id/check-keys sends the card a harmless command
// secured with its pending key set, if it has one, then with its own set,
// and records which works (key custodians and admins; no approval, since it
// loads no keys).

// keyRotationRequest: POST /key-rotations. The campaign fields (name, cards,
// schedule, send window, throttle, start) are those of POST /campaigns;
// application_id is the application the PUT KEY is sent to.
type keyRotationRequest struct {
	Name              string   `json:"name"`
	ApplicationID     *string  `json:"application_id"`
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
	p := keyrotation.Params{ToKVN: req.ToKVN, NewKeys: req.NewKeys}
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
// application, whose PUT KEY the engine builds per card (the engine adds the
// key checks it may need).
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
	if err := keyApplication(app, "a key rotation"); err != nil {
		return nil, app, err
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
	n, err := keyrotation.New(a.keys, tx, nil).Prepare(ctx, tx, campaignID, p)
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

// keyApplication checks that app can carry a key rotation or a key check:
// it ciphers its commands and always answers, so the answer tells what the
// card did.
func keyApplication(app db.Application, what string) error {
	if app.PORMode != "REPLY_ALWAYS" {
		return errInvalid("Application %s answers %s; %s needs por_mode REPLY_ALWAYS.", app.Name, app.PORMode, what)
	}
	if !app.Ciphered {
		return errInvalid("Application %s does not cipher its commands; %s needs a ciphered application.", app.Name, what)
	}
	return nil
}

// checkCardKeys: POST /cards/:id/check-keys. Starts a key_check campaign for
// the card over the first application of its profile that suits it.
func (a *API) checkCardKeys(c *gin.Context) {
	id, err := pathUUID(c, "id")
	if err != nil {
		a.fail(c, err)
		return
	}
	ctx := c.Request.Context()
	card, err := a.loadCard(ctx, id)
	if err != nil {
		a.fail(c, err)
		return
	}
	var apps []db.Application
	if err := a.db.WithContext(ctx).Where("profile_id = ?", card.ProfileID).Order("name, id").Find(&apps).Error; err != nil {
		a.fail(c, err)
		return
	}
	var app *db.Application
	for i := range apps {
		if keyApplication(apps[i], "a key check") == nil {
			app = &apps[i]
			break
		}
	}
	if app == nil {
		a.fail(c, errInvalid("The card's profile has no ciphered application with por_mode REPLY_ALWAYS; a key check needs one."))
		return
	}
	appID := app.ID.String()
	a.saveCampaign(c, createCampaignRequest{
		Name: "Check card keys " + card.ICCID, ApplicationID: &appID, CardIDs: []string{id.String()},
		createCampaignTiming: createCampaignTiming{Start: true}, keyCheck: true,
	})
}

// keyCheckCampaign fills in a key check campaign: one harmless command to the
// application; the engine secures it per card with the keys it checks.
func (a *API) keyCheckCampaign(ctx context.Context, camp *db.Campaign, req createCampaignRequest) ([]db.CampaignCommand, db.Application, error) {
	app, err := a.loadApplicationByID(ctx, *req.ApplicationID)
	if err != nil {
		return nil, app, err
	}
	if err := keyApplication(app, "a key check"); err != nil {
		return nil, app, err
	}
	tid := keyrotation.CheckType
	camp.CampaignType, camp.TemplateID, camp.Summary = keyrotation.CheckType, &tid, "Check which key set the card answers"
	return []db.CampaignCommand{{ID: uuid.New(), Sequence: 1, ApplicationID: app.ID, Script: []byte{}, ExpectResponse: true}}, app, nil
}
