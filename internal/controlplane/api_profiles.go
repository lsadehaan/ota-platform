package controlplane

import (
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"

	"ota-platform/internal/db"
	"ota-platform/internal/execstate"
	"ota-platform/internal/executor"
)

// Application enums (docs/api-v1.md).
var (
	algos       = []string{"DES", "AES"}
	desKicModes = []string{"DES_CBC", "TRIPLE_DES_CBC_2_KEYS", "TRIPLE_DES_CBC_3_KEYS"}
	certModes   = []string{"NO_SECURITY", "RC", "CC"}
	counterMode = []string{"NO_COUNTER", "COUNTER_NO_REPLAY", "COUNTER_MUST_BE_HIGHER", "COUNTER_MUST_BE_ONE_HIGHER"}
	porModes    = []string{"NO_REPLY", "REPLY_ALWAYS", "REPLY_ON_ERROR"}
	porProtos   = []string{"SMS_DELIVER_REPORT", "SMS_SUBMIT"}
)

type applicationView struct {
	ID                uuid.UUID `json:"id"`
	ProfileID         uuid.UUID `json:"profile_id"`
	Name              string    `json:"name"`
	TAR               string    `json:"tar"`
	KIcAlgo           string    `json:"kic_algo"`
	KIcMode           string    `json:"kic_mode"`
	KIcKeysetID       int       `json:"kic_keyset_id"`
	KIdAlgo           string    `json:"kid_algo"`
	KIdMode           string    `json:"kid_mode"`
	KIdKeysetID       int       `json:"kid_keyset_id"`
	CertificationMode string    `json:"certification_mode"`
	Ciphered          bool      `json:"ciphered"`
	CounterMode       string    `json:"counter_mode"`
	PORMode           string    `json:"por_mode"`
	PORProtocol       string    `json:"por_protocol"`
	PORCiphered       bool      `json:"por_ciphered"`
	PORCertMode       string    `json:"por_cert_mode"`
}

func appView(app db.Application) applicationView {
	return applicationView{
		ID: app.ID, ProfileID: app.ProfileID, Name: app.Name, TAR: lowerHex(app.TAR),
		KIcAlgo: app.KIcAlgo, KIcMode: app.KIcMode, KIcKeysetID: int(app.KIcKeysetID),
		KIdAlgo: app.KIdAlgo, KIdMode: app.KIdMode, KIdKeysetID: int(app.KIdKeysetID),
		CertificationMode: app.CertificationMode, Ciphered: app.Ciphered, CounterMode: app.CounterMode,
		PORMode: app.PORMode, PORProtocol: app.PORProtocol, PORCiphered: app.PORCiphered, PORCertMode: app.PORCertMode,
	}
}

type profileView struct {
	ID           uuid.UUID         `json:"id"`
	Name         string            `json:"name"`
	PID          int               `json:"pid"`
	DCS          int               `json:"dcs"`
	BufferSize   int               `json:"buffer_size"`
	MaxConcatSMS int               `json:"max_concat_sms"`
	CreatedAt    time.Time         `json:"created_at"`
	CardCount    int64             `json:"card_count"`
	Applications []applicationView `json:"applications"`
}

// profileFields is the writable part of a profile; nil = not given.
type profileFields struct {
	Name         *string `json:"name"`
	PID          *int    `json:"pid"`
	DCS          *int    `json:"dcs"`
	BufferSize   *int    `json:"buffer_size"`
	MaxConcatSMS *int    `json:"max_concat_sms"`
}

// applicationFields is the writable part of an application; nil = not given.
type applicationFields struct {
	Name              *string `json:"name"`
	TAR               *string `json:"tar"`
	KIcAlgo           *string `json:"kic_algo"`
	KIcMode           *string `json:"kic_mode"`
	KIcKeysetID       *int    `json:"kic_keyset_id"`
	KIdAlgo           *string `json:"kid_algo"`
	KIdMode           *string `json:"kid_mode"`
	KIdKeysetID       *int    `json:"kid_keyset_id"`
	CertificationMode *string `json:"certification_mode"`
	Ciphered          *bool   `json:"ciphered"`
	CounterMode       *string `json:"counter_mode"`
	PORMode           *string `json:"por_mode"`
	PORProtocol       *string `json:"por_protocol"`
	PORCiphered       *bool   `json:"por_ciphered"`
	PORCertMode       *string `json:"por_cert_mode"`
}

// applyProfile copies the given fields onto p and validates the result. On
// create every field is required.
func applyProfile(p *db.Profile, f profileFields, create bool) error {
	if create {
		for name, missing := range map[string]bool{
			"name": f.Name == nil, "pid": f.PID == nil, "dcs": f.DCS == nil,
			"buffer_size": f.BufferSize == nil, "max_concat_sms": f.MaxConcatSMS == nil,
		} {
			if missing {
				return errInvalid("%s is required.", name)
			}
		}
	}
	if f.Name != nil {
		p.Name = strings.TrimSpace(*f.Name)
		if p.Name == "" {
			return errInvalid("Give the profile a name.")
		}
	}
	if f.PID != nil {
		if *f.PID < 0 || *f.PID > 255 {
			return errInvalid("pid must be 0–255.")
		}
		p.PID = int16(*f.PID)
	}
	if f.DCS != nil {
		if *f.DCS < 0 || *f.DCS > 255 {
			return errInvalid("dcs must be 0–255.")
		}
		p.DCS = int16(*f.DCS)
	}
	if f.BufferSize != nil {
		if *f.BufferSize < 1 || *f.BufferSize > 65535 {
			return errInvalid("buffer_size must be 1–65535.")
		}
		p.BufferSize = *f.BufferSize
	}
	if f.MaxConcatSMS != nil {
		if *f.MaxConcatSMS < 1 || *f.MaxConcatSMS > 255 {
			return errInvalid("max_concat_sms must be 1–255.")
		}
		p.MaxConcatSMS = *f.MaxConcatSMS
	}
	return nil
}

func setEnum(dst *string, v *string, field string, allowed []string) error {
	if v == nil {
		return nil
	}
	s := strings.ToUpper(strings.TrimSpace(*v))
	if !slices.Contains(allowed, s) {
		return errInvalid("%s must be one of %s.", field, strings.Join(allowed, ", "))
	}
	*dst = s
	return nil
}

func setKeyset(dst *int16, v *int, field string) error {
	if v == nil {
		return nil
	}
	if *v < 1 || *v > 15 {
		return errInvalid("%s must be 1–15.", field)
	}
	*dst = int16(*v)
	return nil
}

// parseTAR accepts 6 hex digits in either case (spaces ignored).
func parseTAR(s string) ([]byte, error) {
	b, err := parseHex(s)
	if err != nil || len(b) != 3 {
		return nil, errInvalid("tar must be 6 hex digits, e.g. b00011.")
	}
	return b, nil
}

// applyApplication copies the given fields onto app and validates the
// result. On create all fields except the two booleans are required.
func applyApplication(app *db.Application, f applicationFields, create bool) error {
	if create {
		required := []struct {
			name    string
			missing bool
		}{
			{"name", f.Name == nil}, {"tar", f.TAR == nil},
			{"kic_algo", f.KIcAlgo == nil}, {"kic_mode", f.KIcMode == nil}, {"kic_keyset_id", f.KIcKeysetID == nil},
			{"kid_algo", f.KIdAlgo == nil}, {"kid_mode", f.KIdMode == nil}, {"kid_keyset_id", f.KIdKeysetID == nil},
			{"certification_mode", f.CertificationMode == nil}, {"counter_mode", f.CounterMode == nil},
			{"por_mode", f.PORMode == nil}, {"por_protocol", f.PORProtocol == nil}, {"por_cert_mode", f.PORCertMode == nil},
		}
		for _, r := range required {
			if r.missing {
				return errInvalid("Application: %s is required.", r.name)
			}
		}
	}
	if f.Name != nil {
		app.Name = strings.TrimSpace(*f.Name)
		if app.Name == "" {
			return errInvalid("Give the application a name.")
		}
	}
	if f.TAR != nil {
		tar, err := parseTAR(*f.TAR)
		if err != nil {
			return err
		}
		app.TAR = tar
	}
	for _, step := range []error{
		setEnum(&app.KIcAlgo, f.KIcAlgo, "kic_algo", algos),
		setEnum(&app.KIcMode, f.KIcMode, "kic_mode", append(slices.Clone(desKicModes), "AES_CBC")),
		setKeyset(&app.KIcKeysetID, f.KIcKeysetID, "kic_keyset_id"),
		setEnum(&app.KIdAlgo, f.KIdAlgo, "kid_algo", algos),
		setEnum(&app.KIdMode, f.KIdMode, "kid_mode", append(slices.Clone(desKicModes), "AES_CMAC")),
		setKeyset(&app.KIdKeysetID, f.KIdKeysetID, "kid_keyset_id"),
		setEnum(&app.CertificationMode, f.CertificationMode, "certification_mode", certModes),
		setEnum(&app.CounterMode, f.CounterMode, "counter_mode", counterMode),
		setEnum(&app.PORMode, f.PORMode, "por_mode", porModes),
		setEnum(&app.PORProtocol, f.PORProtocol, "por_protocol", porProtos),
		setEnum(&app.PORCertMode, f.PORCertMode, "por_cert_mode", certModes),
	} {
		if step != nil {
			return step
		}
	}
	if f.Ciphered != nil {
		app.Ciphered = *f.Ciphered
	}
	if f.PORCiphered != nil {
		app.PORCiphered = *f.PORCiphered
	}
	if (app.KIcAlgo == "AES") != (app.KIcMode == "AES_CBC") {
		return errInvalid("kic_mode %s does not fit kic_algo %s.", app.KIcMode, app.KIcAlgo)
	}
	if (app.KIdAlgo == "AES") != (app.KIdMode == "AES_CMAC") {
		return errInvalid("kid_mode %s does not fit kid_algo %s.", app.KIdMode, app.KIdAlgo)
	}
	// SPI rules a card enforces (TS 102 225 5.1.1, 5.1.2, 5.1.3.1), checked by
	// the packet builder itself, so a profile is refused here and not card by
	// card at send time.
	sp := executor.SecurityProfileOf(&execstate.CampaignCommandCache{
		CertMode: app.CertificationMode, Ciphered: app.Ciphered, CounterMode: app.CounterMode,
		PORMode: app.PORMode, PORCertMode: app.PORCertMode, PORCiphered: app.PORCiphered, PORProtocol: app.PORProtocol,
		KIcAlgo: app.KIcAlgo, KIcMode: app.KIcMode, KIcKeysetID: int(app.KIcKeysetID),
		KIdAlgo: app.KIdAlgo, KIdMode: app.KIdMode, KIdKeysetID: int(app.KIdKeysetID),
	})
	if err := sp.Validate(); err != nil {
		return errInvalid("%s.", profileRuleText(err))
	}
	return nil
}

// profileRuleText words the packet builder's rule for a person.
func profileRuleText(err error) string {
	msg := strings.TrimPrefix(err.Error(), "gsm0348: ")
	switch {
	case strings.Contains(msg, "PoR RC/CC"):
		return "por_cert_mode must be NO_SECURITY or the certification_mode"
	case strings.Contains(msg, "ciphered PoR"):
		return "A ciphered PoR needs a ciphered command with a CC"
	case strings.Contains(msg, "AES needs counter"):
		return "AES needs counter_mode COUNTER_MUST_BE_HIGHER or COUNTER_MUST_BE_ONE_HIGHER"
	}
	return strings.ToUpper(msg[:1]) + msg[1:]
}

// applicationWriteError maps constraint violations of an application write.
func applicationWriteError(err error, tar []byte) error {
	if isUniqueViolation(err, "applications_profile_id_tar_key") {
		return errConflict("This profile already has an application with TAR %s.", lowerHex(tar))
	}
	return err
}

// profileViews loads profiles with their applications and card counts, in
// the order of ids.
func (a *API) profileViews(c *gin.Context, ids []uuid.UUID) ([]profileView, error) {
	out := make([]profileView, 0, len(ids))
	if len(ids) == 0 {
		return out, nil
	}
	ctx := c.Request.Context()
	var profiles []db.Profile
	if err := a.db.WithContext(ctx).Where("id IN ?", ids).
		Preload("Applications", func(tx *gorm.DB) *gorm.DB { return tx.Order("tar") }).
		Find(&profiles).Error; err != nil {
		return nil, err
	}
	var counts []struct {
		ProfileID uuid.UUID
		N         int64
	}
	if err := a.db.WithContext(ctx).Raw(
		"SELECT profile_id, count(*) AS n FROM cards WHERE profile_id IN ? GROUP BY profile_id", ids).Scan(&counts).Error; err != nil {
		return nil, err
	}
	countBy := make(map[uuid.UUID]int64, len(counts))
	for _, n := range counts {
		countBy[n.ProfileID] = n.N
	}
	byID := make(map[uuid.UUID]db.Profile, len(profiles))
	for _, p := range profiles {
		byID[p.ID] = p
	}
	for _, id := range ids {
		p, ok := byID[id]
		if !ok {
			continue
		}
		apps := make([]applicationView, 0, len(p.Applications))
		for _, app := range p.Applications {
			apps = append(apps, appView(app))
		}
		out = append(out, profileView{
			ID: p.ID, Name: p.Name, PID: int(p.PID), DCS: int(p.DCS), BufferSize: p.BufferSize,
			MaxConcatSMS: p.MaxConcatSMS, CreatedAt: p.CreatedAt.UTC(), CardCount: countBy[p.ID], Applications: apps,
		})
	}
	return out, nil
}

func (a *API) profileView(c *gin.Context, id uuid.UUID) (profileView, error) {
	views, err := a.profileViews(c, []uuid.UUID{id})
	if err != nil {
		return profileView{}, err
	}
	if len(views) == 0 {
		return profileView{}, errNotFound("No profile with this ID.")
	}
	return views[0], nil
}

func (a *API) listProfiles(c *gin.Context) {
	p, err := paging(c)
	if err != nil {
		a.fail(c, err)
		return
	}
	q := a.db.WithContext(c.Request.Context()).Model(&db.Profile{})
	if search := strings.TrimSpace(c.Query("search")); search != "" {
		q = q.Where("name ILIKE ?", "%"+escapeLike(search)+"%")
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		a.fail(c, err)
		return
	}
	var ids []uuid.UUID
	if err := q.Order("name").Offset(p.offset()).Limit(p.Size).Pluck("id", &ids).Error; err != nil {
		a.fail(c, err)
		return
	}
	views, err := a.profileViews(c, ids)
	if err != nil {
		a.fail(c, err)
		return
	}
	listResponse(c, views, total, p)
}

func (a *API) getProfile(c *gin.Context) {
	id, err := pathUUID(c, "id")
	if err != nil {
		a.fail(c, err)
		return
	}
	v, err := a.profileView(c, id)
	if err != nil {
		a.fail(c, err)
		return
	}
	single(c, http.StatusOK, v)
}

func (a *API) createProfile(c *gin.Context) {
	var req struct {
		profileFields
		Applications []applicationFields `json:"applications"`
	}
	if err := bindJSON(c, &req); err != nil {
		a.fail(c, err)
		return
	}
	profile := db.Profile{ID: uuid.New()}
	if err := applyProfile(&profile, req.profileFields, true); err != nil {
		a.fail(c, err)
		return
	}
	apps := make([]db.Application, 0, len(req.Applications))
	seen := map[string]bool{}
	for _, f := range req.Applications {
		app := db.Application{ID: uuid.New(), ProfileID: profile.ID}
		if err := applyApplication(&app, f, true); err != nil {
			a.fail(c, err)
			return
		}
		if seen[lowerHex(app.TAR)] {
			a.fail(c, errConflict("TAR %s is listed twice.", lowerHex(app.TAR)))
			return
		}
		seen[lowerHex(app.TAR)] = true
		apps = append(apps, app)
	}
	err := a.db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		if err := tx.Omit("Applications", "Cards").Create(&profile).Error; err != nil {
			if isUniqueViolation(err, "profiles_name_key") {
				return errConflict("A profile named %q already exists.", profile.Name)
			}
			return err
		}
		for i := range apps {
			if err := tx.Omit("Profile").Create(&apps[i]).Error; err != nil {
				return applicationWriteError(err, apps[i].TAR)
			}
		}
		return nil
	})
	if err != nil {
		a.fail(c, err)
		return
	}
	v, err := a.profileView(c, profile.ID)
	if err != nil {
		a.fail(c, err)
		return
	}
	single(c, http.StatusCreated, v)
}

func (a *API) loadProfile(c *gin.Context, id uuid.UUID) (db.Profile, error) {
	var p db.Profile
	if err := a.db.WithContext(c.Request.Context()).First(&p, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return p, errNotFound("No profile with this ID.")
		}
		return p, err
	}
	return p, nil
}

func (a *API) updateProfile(c *gin.Context) {
	id, err := pathUUID(c, "id")
	if err != nil {
		a.fail(c, err)
		return
	}
	var req profileFields
	if err := bindJSON(c, &req); err != nil {
		a.fail(c, err)
		return
	}
	profile, err := a.loadProfile(c, id)
	if err != nil {
		a.fail(c, err)
		return
	}
	if err := applyProfile(&profile, req, false); err != nil {
		a.fail(c, err)
		return
	}
	if err := a.db.WithContext(c.Request.Context()).Model(&db.Profile{}).Where("id = ?", id).Updates(map[string]any{
		"name": profile.Name, "pid": profile.PID, "dcs": profile.DCS,
		"buffer_size": profile.BufferSize, "max_concat_sms": profile.MaxConcatSMS,
	}).Error; err != nil {
		if isUniqueViolation(err, "profiles_name_key") {
			a.fail(c, errConflict("A profile named %q already exists.", profile.Name))
			return
		}
		a.fail(c, err)
		return
	}
	v, err := a.profileView(c, id)
	if err != nil {
		a.fail(c, err)
		return
	}
	single(c, http.StatusOK, v)
}

func (a *API) deleteProfile(c *gin.Context) {
	id, err := pathUUID(c, "id")
	if err != nil {
		a.fail(c, err)
		return
	}
	ctx := c.Request.Context()
	if _, err := a.loadProfile(c, id); err != nil {
		a.fail(c, err)
		return
	}
	var cards int64
	if err := a.db.WithContext(ctx).Model(&db.Card{}).Where("profile_id = ?", id).Count(&cards).Error; err != nil {
		a.fail(c, err)
		return
	}
	if cards > 0 {
		a.fail(c, errConflict("%d card(s) use this profile. Delete or move them first.", cards))
		return
	}
	if err := a.db.WithContext(ctx).Delete(&db.Profile{}, "id = ?", id).Error; err != nil {
		if isForeignKeyViolation(err) {
			a.fail(c, errConflict("Campaigns use applications of this profile, so it cannot be deleted."))
			return
		}
		a.fail(c, err)
		return
	}
	single(c, http.StatusOK, gin.H{"id": id})
}

func (a *API) createApplication(c *gin.Context) {
	profileID, err := pathUUID(c, "id")
	if err != nil {
		a.fail(c, err)
		return
	}
	var req applicationFields
	if err := bindJSON(c, &req); err != nil {
		a.fail(c, err)
		return
	}
	if _, err := a.loadProfile(c, profileID); err != nil {
		a.fail(c, err)
		return
	}
	app := db.Application{ID: uuid.New(), ProfileID: profileID}
	if err := applyApplication(&app, req, true); err != nil {
		a.fail(c, err)
		return
	}
	if err := a.db.WithContext(c.Request.Context()).Omit("Profile").Create(&app).Error; err != nil {
		a.fail(c, applicationWriteError(err, app.TAR))
		return
	}
	single(c, http.StatusCreated, appView(app))
}

func (a *API) loadApplication(c *gin.Context) (db.Application, error) {
	var app db.Application
	profileID, err := pathUUID(c, "id")
	if err != nil {
		return app, err
	}
	appID, err := pathUUID(c, "appId")
	if err != nil {
		return app, err
	}
	if err := a.db.WithContext(c.Request.Context()).First(&app, "id = ? AND profile_id = ?", appID, profileID).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return app, errNotFound("No application with this ID in this profile.")
		}
		return app, err
	}
	return app, nil
}

func (a *API) updateApplication(c *gin.Context) {
	app, err := a.loadApplication(c)
	if err != nil {
		a.fail(c, err)
		return
	}
	var req applicationFields
	if err := bindJSON(c, &req); err != nil {
		a.fail(c, err)
		return
	}
	if err := applyApplication(&app, req, false); err != nil {
		a.fail(c, err)
		return
	}
	if err := a.db.WithContext(c.Request.Context()).Omit("Profile").Save(&app).Error; err != nil {
		a.fail(c, applicationWriteError(err, app.TAR))
		return
	}
	single(c, http.StatusOK, appView(app))
}

func (a *API) deleteApplication(c *gin.Context) {
	app, err := a.loadApplication(c)
	if err != nil {
		a.fail(c, err)
		return
	}
	if err := a.db.WithContext(c.Request.Context()).Delete(&db.Application{}, "id = ?", app.ID).Error; err != nil {
		if isForeignKeyViolation(err) {
			a.fail(c, errConflict("Campaigns use this application, so it cannot be deleted."))
			return
		}
		a.fail(c, err)
		return
	}
	single(c, http.StatusOK, gin.H{"id": app.ID})
}

// ---- presets ----

type presetProfile struct {
	Name         string `json:"name"`
	PID          int    `json:"pid"`
	DCS          int    `json:"dcs"`
	BufferSize   int    `json:"buffer_size"`
	MaxConcatSMS int    `json:"max_concat_sms"`
}

type presetApplication struct {
	Name              string `json:"name"`
	TAR               string `json:"tar"`
	KIcAlgo           string `json:"kic_algo"`
	KIcMode           string `json:"kic_mode"`
	KIcKeysetID       int    `json:"kic_keyset_id"`
	KIdAlgo           string `json:"kid_algo"`
	KIdMode           string `json:"kid_mode"`
	KIdKeysetID       int    `json:"kid_keyset_id"`
	CertificationMode string `json:"certification_mode"`
	Ciphered          bool   `json:"ciphered"`
	CounterMode       string `json:"counter_mode"`
	PORMode           string `json:"por_mode"`
	PORProtocol       string `json:"por_protocol"`
	PORCiphered       bool   `json:"por_ciphered"`
	PORCertMode       string `json:"por_cert_mode"`
}

type preset struct {
	ID          string            `json:"id"`
	Name        string            `json:"name"`
	Description string            `json:"description"`
	Profile     presetProfile     `json:"profile"`
	Application presetApplication `json:"application"`
}

// The lab's software SIM (onomondo-uicc): SMS-PP data download framing
// (PID 7F, DCS F6, one SMS) and USIM RFM TARs with AES keyset 3, CC +
// ciphering, PoR CC + ciphered in the SMS-DELIVER-REPORT. Same values as the
// lab's ota/tools/ota_api.py registers.
var labProfile = presetProfile{Name: "telco-lab onomondo-uicc", PID: 0x7F, DCS: 0xF6, BufferSize: 140, MaxConcatSMS: 1}

func labApplication(tar string) presetApplication {
	return presetApplication{
		Name: "USIM RFM " + tar, TAR: tar,
		KIcAlgo: "AES", KIcMode: "AES_CBC", KIcKeysetID: 3,
		KIdAlgo: "AES", KIdMode: "AES_CMAC", KIdKeysetID: 3,
		CertificationMode: "CC", Ciphered: true, CounterMode: "COUNTER_MUST_BE_HIGHER",
		PORMode: "REPLY_ALWAYS", PORProtocol: "SMS_DELIVER_REPORT", PORCiphered: true, PORCertMode: "CC",
	}
}

var presets = []preset{
	{
		ID:          "lab-onomondo",
		Name:        "Lab software SIM (onomondo-uicc)",
		Description: "AES keyset 3, CC and ciphering, PoR in the delivery report; USIM RFM TAR b00011",
		Profile:     labProfile,
		Application: labApplication("b00011"),
	},
	{
		ID:          "lab-onomondo-b00012",
		Name:        "Lab software SIM (onomondo-uicc), TAR b00012",
		Description: "Same settings as lab-onomondo on the second USIM RFM TAR b00012",
		Profile:     labProfile,
		Application: labApplication("b00012"),
	},
}

func (a *API) listPresets(c *gin.Context) {
	single(c, http.StatusOK, presets)
}
