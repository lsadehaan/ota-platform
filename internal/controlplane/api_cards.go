package controlplane

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"
	"gorm.io/gorm"

	"ota-platform/internal/db"
	"ota-platform/internal/keyrotation"
	"ota-platform/internal/keystore"
	"ota-platform/internal/store"
)

var (
	reICCID  = regexp.MustCompile(`^[0-9]{17,19}[0-9F]$`)
	reIMSI   = regexp.MustCompile(`^[0-9]{6,15}$`)
	reMSISDN = regexp.MustCompile(`^[0-9]{1,15}$`)
)

var cardStatuses = []string{"active", "inactive", "blocked"}

type cardView struct {
	ID             uuid.UUID  `json:"id"`
	ICCID          string     `json:"iccid" gorm:"column:iccid"`
	IMSI           string     `json:"imsi" gorm:"column:imsi"`
	MSISDN         string     `json:"msisdn" gorm:"column:msisdn"`
	ProfileID      uuid.UUID  `json:"profile_id"`
	ProfileName    string     `json:"profile_name"`
	Status         string     `json:"status"`
	KVN            int        `json:"kvn" gorm:"column:kvn"`
	KeyState       *string    `json:"key_state"`
	KeyStateAt     *time.Time `json:"key_state_at"`
	CreatedAt      time.Time  `json:"created_at"`
	BusyCampaignID *uuid.UUID `json:"busy_campaign_id"`
}

const cardViewSelect = `
	SELECT c.id, c.iccid, c.imsi, c.msisdn, c.profile_id, p.name AS profile_name, c.status,
	       c.kvn, c.key_state, c.key_state_at, c.created_at, l.campaign_id AS busy_campaign_id
	FROM cards c
	JOIN profiles p ON p.id = c.profile_id
	LEFT JOIN card_leases l ON l.card_id = c.id`

func (a *API) cardViews(ctx context.Context, where string, args ...any) ([]cardView, error) {
	out := []cardView{}
	if err := a.db.WithContext(ctx).Raw(cardViewSelect+" "+where, args...).Scan(&out).Error; err != nil {
		return nil, err
	}
	for i := range out {
		out[i].CreatedAt = out[i].CreatedAt.UTC()
		if out[i].KeyStateAt != nil {
			t := out[i].KeyStateAt.UTC()
			out[i].KeyStateAt = &t
		}
	}
	return out, nil
}

func (a *API) cardView(ctx context.Context, id uuid.UUID) (cardView, error) {
	views, err := a.cardViews(ctx, "WHERE c.id = ?", id)
	if err != nil {
		return cardView{}, err
	}
	if len(views) == 0 {
		return cardView{}, errNotFound("No card with this ID.")
	}
	return views[0], nil
}

// ---- validation ----

func normalizeICCID(s string) (string, error) {
	s = strings.ToUpper(strings.ReplaceAll(strings.TrimSpace(s), " ", ""))
	if !reICCID.MatchString(s) {
		return "", errInvalid("ICCID must be 18–20 digits (a trailing F is allowed).")
	}
	return s, nil
}

func normalizeIMSI(s string) (string, error) {
	s = strings.ReplaceAll(strings.TrimSpace(s), " ", "")
	if !reIMSI.MatchString(s) {
		return "", errInvalid("IMSI must be 6–15 digits.")
	}
	return s, nil
}

func normalizeMSISDN(s string) (string, error) {
	s = strings.ReplaceAll(strings.TrimSpace(s), " ", "")
	if !reMSISDN.MatchString(s) {
		return "", errInvalid("MSISDN must be 1–15 digits, without +.")
	}
	return s, nil
}

// keyLengths are the valid key sizes in bytes per algorithm.
var keyLengths = map[string][]int{"DES": {8, 16, 24}, "AES": {16, 24, 32}}

// profileAlgos returns the KIc and KID algorithms the profile's applications use.
func (a *API) profileAlgos(ctx context.Context, profileID uuid.UUID) (kic, kid []string, err error) {
	var apps []db.Application
	if err := a.db.WithContext(ctx).Select("kic_algo", "kid_algo").Where("profile_id = ?", profileID).Find(&apps).Error; err != nil {
		return nil, nil, err
	}
	for _, app := range apps {
		if !slices.Contains(kic, app.KIcAlgo) {
			kic = append(kic, app.KIcAlgo)
		}
		if !slices.Contains(kid, app.KIdAlgo) {
			kid = append(kid, app.KIdAlgo)
		}
	}
	return kic, kid, nil
}

// checkKey validates a key's length for every algorithm in algos (any of
// 8/16/24/32 bytes if the profile has no applications yet).
func checkKey(name string, key []byte, algos []string) error {
	if len(algos) == 0 {
		if !slices.Contains([]int{8, 16, 24, 32}, len(key)) {
			return errInvalid("%s must be 8, 16, 24 or 32 bytes (got %d).", name, len(key))
		}
		return nil
	}
	for _, algo := range algos {
		if !slices.Contains(keyLengths[algo], len(key)) {
			return errInvalid("%s is %d bytes; the profile's %s applications need %v bytes.", name, len(key), algo, keyLengths[algo])
		}
	}
	return nil
}

func parseKey(name, s string) ([]byte, error) {
	b, err := parseHex(s)
	if err != nil || len(b) == 0 {
		return nil, errInvalid("%s must be hex.", name)
	}
	return b, nil
}

// cardFields is the writable part of a card; nil = not given.
type cardFields struct {
	ICCID     *string `json:"iccid"`
	IMSI      *string `json:"imsi"`
	MSISDN    *string `json:"msisdn"`
	ProfileID *string `json:"profile_id"`
	KVN       *int    `json:"kvn"`
	KIc       *string `json:"kic"`
	KID       *string `json:"kid"`
	KEK       *string `json:"kek"`
	Status    *string `json:"status"`
}

// cardKeyInput are the SCP80 keys given with a card write (nil = not given);
// newKVN: the write changes the card's key set.
type cardKeyInput struct {
	kic, kid, kek []byte
	clearKEK      bool
	newKVN        bool
}

func (k *cardKeyInput) any() bool {
	return k.kic != nil || k.kid != nil || k.kek != nil || k.clearKEK || k.newKVN
}

func (k *cardKeyInput) wipe() {
	clear(k.kic)
	clear(k.kid)
	clear(k.kek)
}

// applyCard copies the given fields onto card and validates the result
// (given keys against the profile's algorithms). On create every field
// except kek and status is required.
func (a *API) applyCard(ctx context.Context, card *db.Card, f cardFields, create bool) (*cardKeyInput, error) {
	keys := &cardKeyInput{}
	err := a.applyCardFields(ctx, card, f, create, keys)
	if err != nil {
		keys.wipe()
		return nil, err
	}
	return keys, nil
}

func (a *API) applyCardFields(ctx context.Context, card *db.Card, f cardFields, create bool, keys *cardKeyInput) error {
	if create {
		for _, r := range []struct {
			name    string
			missing bool
		}{
			{"iccid", f.ICCID == nil}, {"imsi", f.IMSI == nil}, {"msisdn", f.MSISDN == nil},
			{"profile_id", f.ProfileID == nil},
		} {
			if r.missing {
				return errInvalid("%s is required.", r.name)
			}
		}
		card.Status = "active"
		card.KVN = 1
	}
	var err error
	if f.ICCID != nil {
		if card.ICCID, err = normalizeICCID(*f.ICCID); err != nil {
			return err
		}
	}
	if f.IMSI != nil {
		if card.IMSI, err = normalizeIMSI(*f.IMSI); err != nil {
			return err
		}
	}
	if f.MSISDN != nil {
		if card.MSISDN, err = normalizeMSISDN(*f.MSISDN); err != nil {
			return err
		}
	}
	if f.ProfileID != nil {
		pid, err := uuid.Parse(*f.ProfileID)
		if err != nil {
			return errInvalid("profile_id is not a valid ID.")
		}
		var n int64
		if err := a.db.WithContext(ctx).Model(&db.Profile{}).Where("id = ?", pid).Count(&n).Error; err != nil {
			return err
		}
		if n == 0 {
			return errInvalid("No profile with ID %s.", pid)
		}
		card.ProfileID = pid
	}
	if f.KVN != nil {
		if *f.KVN < 1 || *f.KVN > keyrotation.MaxKVN {
			return errInvalid("kvn is the card's OTA key set, 1–%d.", keyrotation.MaxKVN)
		}
		keys.newKVN = !create && int(card.KVN) != *f.KVN
		card.KVN = int16(*f.KVN)
	}
	if f.KIc != nil {
		if keys.kic, err = parseKey("kic", *f.KIc); err != nil {
			return err
		}
	}
	if f.KID != nil {
		if keys.kid, err = parseKey("kid", *f.KID); err != nil {
			return err
		}
	}
	if f.KEK != nil {
		if strings.TrimSpace(*f.KEK) == "" {
			keys.clearKEK = true
		} else if keys.kek, err = parseKey("kek", *f.KEK); err != nil {
			return err
		}
	}
	if f.Status != nil {
		s := strings.ToLower(strings.TrimSpace(*f.Status))
		if !slices.Contains(cardStatuses, s) {
			return errInvalid("status must be active, inactive or blocked.")
		}
		card.Status = s
	}
	kicAlgos, kidAlgos, err := a.profileAlgos(ctx, card.ProfileID)
	if err != nil {
		return err
	}
	if keys.kic != nil {
		if err := checkKey("kic", keys.kic, kicAlgos); err != nil {
			return err
		}
	}
	if keys.kek != nil {
		if err := checkKey("kek", keys.kek, kicAlgos); err != nil {
			return err
		}
	}
	if keys.kid != nil {
		return checkKey("kid", keys.kid, kidAlgos)
	}
	return nil
}

// writeCardKeys stores the given SCP80 keys in the key store, inside tx, in
// the card's key set; a cleared KEK is removed. A card moved to another key
// set must have its KIc and KID there.
func (a *API) writeCardKeys(ctx context.Context, tx *gorm.DB, card db.Card, keys *cardKeyInput) error {
	if keys.clearKEK {
		if err := a.keys.DeleteKeys(ctx, tx, card.ID, keystore.TypeKIK); err != nil {
			return err
		}
	}
	if keys.kic != nil || keys.kid != nil || keys.kek != nil {
		kicAlg, kidAlg, err := keystore.ProfileAlgorithms(ctx, tx, card.ProfileID)
		if err != nil {
			return err
		}
		if err := a.keys.PutKeys(ctx, tx, card.ID, "api:cards", keystore.SCP80Set(byte(card.KVN), kicAlg, kidAlg, keys.kic, keys.kid, keys.kek)); err != nil {
			return errInvalid("%s", strings.TrimPrefix(err.Error(), "keystore: "))
		}
	}
	if keys.newKVN {
		var n int64
		if err := tx.WithContext(ctx).Raw(`SELECT count(DISTINCT key_type) FROM card_keys WHERE card_id = ? AND kvn = ? AND status = 'active'
			AND key_type IN ('scp80_kic', 'scp80_kid')`, card.ID, int(card.KVN)).Scan(&n).Error; err != nil {
			return err
		}
		if n != 2 {
			return errInvalid("The card has no active KIc and KID in key set %02X; give them with the change.", card.KVN)
		}
	}
	return nil
}

// cardWriteError maps the unique constraints of cards to 409s.
func cardWriteError(err error, card db.Card) error {
	switch {
	case isUniqueViolation(err, "cards_iccid_key"):
		return errConflict("A card with ICCID %s already exists.", card.ICCID)
	case isUniqueViolation(err, "cards_msisdn_key"):
		return errConflict("A card with MSISDN %s already exists.", card.MSISDN)
	case isUniqueViolation(err, ""):
		return errConflict("A card with this ICCID or MSISDN already exists.")
	}
	return err
}

// ---- handlers ----

func (a *API) listCards(c *gin.Context) {
	p, err := paging(c)
	if err != nil {
		a.fail(c, err)
		return
	}
	conds := []string{"TRUE"}
	var args []any
	if q := strings.TrimSpace(c.Query("q")); q != "" {
		like := "%" + escapeLike(q) + "%"
		conds = append(conds, "(c.iccid ILIKE ? OR c.imsi ILIKE ? OR c.msisdn ILIKE ?)")
		args = append(args, like, like, like)
	}
	profileID, err := queryUUID(c, "profile_id")
	if err != nil {
		a.fail(c, err)
		return
	}
	if profileID != nil {
		conds = append(conds, "c.profile_id = ?")
		args = append(args, *profileID)
	}
	if status := c.Query("status"); status != "" {
		conds = append(conds, "c.status = ?")
		args = append(args, status)
	}
	where := "WHERE " + strings.Join(conds, " AND ")
	ctx := c.Request.Context()
	var total int64
	if err := a.db.WithContext(ctx).Raw("SELECT count(*) FROM cards c "+where, args...).Scan(&total).Error; err != nil {
		a.fail(c, err)
		return
	}
	views, err := a.cardViews(ctx, where+" ORDER BY c.created_at DESC, c.iccid LIMIT ? OFFSET ?", append(args, p.Size, p.offset())...)
	if err != nil {
		a.fail(c, err)
		return
	}
	listResponse(c, views, total, p)
}

// cardWriteAllowed: a card write with keys needs the keys permission (key
// custodian or admin), one without keys the operate permission.
func cardWriteAllowed(c *gin.Context, keys *cardKeyInput) error {
	role := currentPrincipal(c).Role
	if keys.any() {
		if !roleAllows(role, permKeys) {
			return newError(http.StatusForbidden, "%s", permissionText(permKeys, role))
		}
		auditDetails(c, map[string]any{"keys_written": true})
		return nil
	}
	if !roleAllows(role, permOperate) {
		return newError(http.StatusForbidden, "%s", permissionText(permOperate, role))
	}
	return nil
}

func (a *API) createCard(c *gin.Context) {
	var req cardFields
	if err := bindJSON(c, &req); err != nil {
		a.fail(c, err)
		return
	}
	ctx := c.Request.Context()
	card := db.Card{ID: uuid.New()}
	keys, err := a.applyCard(ctx, &card, req, true)
	if err != nil {
		a.fail(c, err)
		return
	}
	defer keys.wipe()
	if err := cardWriteAllowed(c, keys); err != nil {
		a.fail(c, err)
		return
	}
	if err := a.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Omit("Profile").Create(&card).Error; err != nil {
			return cardWriteError(err, card)
		}
		return a.writeCardKeys(ctx, tx, card, keys)
	}); err != nil {
		a.fail(c, err)
		return
	}
	v, err := a.cardView(ctx, card.ID)
	if err != nil {
		a.fail(c, err)
		return
	}
	single(c, http.StatusCreated, v)
}

func (a *API) getCard(c *gin.Context) {
	id, err := pathUUID(c, "id")
	if err != nil {
		a.fail(c, err)
		return
	}
	v, err := a.cardView(c.Request.Context(), id)
	if err != nil {
		a.fail(c, err)
		return
	}
	single(c, http.StatusOK, v)
}

func (a *API) loadCard(ctx context.Context, id uuid.UUID) (db.Card, error) {
	var card db.Card
	if err := a.db.WithContext(ctx).First(&card, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return card, errNotFound("No card with this ID.")
		}
		return card, err
	}
	return card, nil
}

func (a *API) updateCard(c *gin.Context) {
	id, err := pathUUID(c, "id")
	if err != nil {
		a.fail(c, err)
		return
	}
	var req cardFields
	if err := bindJSON(c, &req); err != nil {
		a.fail(c, err)
		return
	}
	ctx := c.Request.Context()
	card, err := a.loadCard(ctx, id)
	if err != nil {
		a.fail(c, err)
		return
	}
	keys, err := a.applyCard(ctx, &card, req, false)
	if err != nil {
		a.fail(c, err)
		return
	}
	defer keys.wipe()
	if err := cardWriteAllowed(c, keys); err != nil {
		a.fail(c, err)
		return
	}
	if err := a.db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&db.Card{}).Where("id = ?", id).Updates(map[string]any{
			"iccid": card.ICCID, "imsi": card.IMSI, "msisdn": card.MSISDN, "profile_id": card.ProfileID, "status": card.Status,
			"kvn": card.KVN,
		}).Error; err != nil {
			return cardWriteError(err, card)
		}
		if keys.any() {
			return a.writeCardKeys(ctx, tx, card, keys)
		}
		return nil
	}); err != nil {
		a.fail(c, err)
		return
	}
	v, err := a.cardView(ctx, id)
	if err != nil {
		a.fail(c, err)
		return
	}
	single(c, http.StatusOK, v)
}

func (a *API) deleteCard(c *gin.Context) {
	id, err := pathUUID(c, "id")
	if err != nil {
		a.fail(c, err)
		return
	}
	ctx := c.Request.Context()
	if _, err := a.loadCard(ctx, id); err != nil {
		a.fail(c, err)
		return
	}
	var busy []string
	if err := a.db.WithContext(ctx).Raw(`
		SELECT cp.name FROM card_leases l JOIN campaigns cp ON cp.id = l.campaign_id WHERE l.card_id = ?
		UNION
		SELECT cp.name FROM campaign_targets t JOIN campaigns cp ON cp.id = t.campaign_id
		WHERE t.card_id = ? AND cp.status IN ('running', 'paused', 'scheduled')`, id, id).Scan(&busy).Error; err != nil {
		a.fail(c, err)
		return
	}
	if len(busy) > 0 {
		a.fail(c, errConflict("The card is in campaign %q, which is not finished. Abort it or wait until it ends.", busy[0]))
		return
	}
	if err := a.db.WithContext(ctx).Delete(&db.Card{}, "id = ?", id).Error; err != nil {
		a.fail(c, err)
		return
	}
	single(c, http.StatusOK, gin.H{"id": id})
}

func (a *API) listCardMessages(c *gin.Context) {
	id, err := pathUUID(c, "id")
	if err != nil {
		a.fail(c, err)
		return
	}
	p, err := paging(c)
	if err != nil {
		a.fail(c, err)
		return
	}
	if _, err := a.loadCard(c.Request.Context(), id); err != nil {
		a.fail(c, err)
		return
	}
	a.respondMessages(c, store.MessageFilter{CardID: &id}, p)
}

// ---- import / export ----

const maxImportErrors = 200

func (a *API) importCards(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 100<<20)
	file, _, err := c.Request.FormFile("file")
	if err != nil {
		a.fail(c, errBadRequest("Send the CSV as the multipart field \"file\"."))
		return
	}
	defer func() { _ = file.Close() }()
	ctx := c.Request.Context()

	reader := csv.NewReader(file)
	reader.FieldsPerRecord = -1
	reader.TrimLeadingSpace = true
	header, err := reader.Read()
	if err != nil {
		a.fail(c, errInvalid("The file has no CSV header."))
		return
	}
	col := map[string]int{}
	for i, name := range header {
		col[strings.ToLower(strings.TrimSpace(strings.TrimPrefix(name, "\ufeff")))] = i
	}
	for _, name := range []string{"iccid", "imsi", "msisdn", "profile_name", "kic", "kid"} {
		if _, ok := col[name]; !ok {
			a.fail(c, errInvalid("The CSV header needs the columns iccid,imsi,msisdn,profile_name,kic,kid (missing %s).", name))
			return
		}
	}

	type profileInfo struct {
		id             uuid.UUID
		kic, kid       []string
		kicAlg, kidAlg string
	}
	profiles := map[string]*profileInfo{}
	lookupProfile := func(name string) (*profileInfo, error) {
		if p, ok := profiles[name]; ok {
			return p, nil
		}
		var prof db.Profile
		if err := a.db.WithContext(ctx).Where("name = ?", name).Limit(1).Find(&prof).Error; err != nil {
			return nil, err
		}
		if prof.ID == uuid.Nil {
			profiles[name] = nil
			return nil, nil
		}
		kic, kid, err := a.profileAlgos(ctx, prof.ID)
		if err != nil {
			return nil, err
		}
		kicAlg, kidAlg, err := keystore.ProfileAlgorithms(ctx, a.db, prof.ID)
		if err != nil {
			return nil, err
		}
		profiles[name] = &profileInfo{id: prof.ID, kic: kic, kid: kid, kicAlg: kicAlg, kidAlg: kidAlg}
		return profiles[name], nil
	}

	var created, skipped, errCount int
	details := []string{}
	addDetail := func(line int, msg string) {
		errCount++
		if len(details) < maxImportErrors {
			details = append(details, fmt.Sprintf("line %d: %s", line, msg))
		}
	}
	field := func(rec []string, name string) string {
		if i := col[name]; i < len(rec) {
			return strings.TrimSpace(rec[i])
		}
		return ""
	}

	sqlDB, err := a.db.DB()
	if err != nil {
		a.fail(c, err)
		return
	}
	conn, err := sqlDB.Conn(ctx)
	if err != nil {
		a.fail(c, err)
		return
	}
	defer func() { _ = conn.Close() }()

	// Cards go in by COPY (duplicates skipped); the keys of the inserted
	// ones then go to the key store as one import batch per flush.
	const batchSize = 5000
	batch := make([]db.Card, 0, batchSize)
	batchKeys := make([]keystore.CardKeys, 0, batchSize)
	wipe := func() {
		for _, ck := range batchKeys {
			for _, ks := range ck.Keysets {
				for _, k := range ks.Keys {
					clear(k.Value)
				}
			}
		}
	}
	defer wipe()
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		res, err := db.BulkInsertCards(ctx, conn, batch)
		if err != nil {
			return err
		}
		created += int(res.Inserted)
		skipped += int(res.Skipped)
		if len(res.InsertedIDs) > 0 {
			inserted := make(map[uuid.UUID]bool, len(res.InsertedIDs))
			for _, id := range res.InsertedIDs {
				inserted[id] = true
			}
			kb := keystore.ImportBatch{Source: "cards-import", CreatedBy: currentPrincipal(c).actor()}
			for i, card := range batch {
				if inserted[card.ID] {
					kb.Cards = append(kb.Cards, batchKeys[i])
				}
			}
			if _, err := a.keys.ImportCards(ctx, kb, keystore.ImportOptions{Mode: keystore.ModeUpsert}); err != nil {
				return fmt.Errorf("store card keys: %w", err)
			}
		}
		wipe()
		batch = batch[:0]
		batchKeys = batchKeys[:0]
		return nil
	}

	line := 1
	for {
		rec, err := reader.Read()
		if err == io.EOF {
			break
		}
		line++
		if err != nil {
			addDetail(line, err.Error())
			continue
		}
		if len(rec) == 1 && strings.TrimSpace(rec[0]) == "" {
			continue
		}
		iccid, err := normalizeICCID(field(rec, "iccid"))
		if err != nil {
			addDetail(line, err.Error())
			continue
		}
		imsi, err := normalizeIMSI(field(rec, "imsi"))
		if err != nil {
			addDetail(line, err.Error())
			continue
		}
		msisdn, err := normalizeMSISDN(field(rec, "msisdn"))
		if err != nil {
			addDetail(line, err.Error())
			continue
		}
		prof, err := lookupProfile(field(rec, "profile_name"))
		if err != nil {
			a.fail(c, err)
			return
		}
		if prof == nil {
			addDetail(line, fmt.Sprintf("no profile named %q", field(rec, "profile_name")))
			continue
		}
		kic, err := parseKey("kic", field(rec, "kic"))
		if err == nil {
			err = checkKey("kic", kic, prof.kic)
		}
		if err != nil {
			addDetail(line, err.Error())
			continue
		}
		kid, err := parseKey("kid", field(rec, "kid"))
		if err == nil {
			err = checkKey("kid", kid, prof.kid)
		}
		if err != nil {
			addDetail(line, err.Error())
			continue
		}
		kvn := 1
		if _, ok := col["kvn"]; ok && field(rec, "kvn") != "" {
			kvn, err = strconv.Atoi(field(rec, "kvn"))
			if err != nil || kvn < 1 || kvn > keyrotation.MaxKVN {
				addDetail(line, fmt.Sprintf("kvn must be the card's OTA key set, 1–%d", keyrotation.MaxKVN))
				continue
			}
		}
		card := db.Card{ID: uuid.New(), ICCID: iccid, IMSI: imsi, MSISDN: msisdn, ProfileID: prof.id, Status: "active", KVN: int16(kvn)}
		var kek []byte
		if _, ok := col["kek"]; ok && field(rec, "kek") != "" {
			if kek, err = parseKey("kek", field(rec, "kek")); err == nil {
				err = checkKey("kek", kek, prof.kic)
			}
			if err != nil {
				addDetail(line, err.Error())
				continue
			}
		}
		batch = append(batch, card)
		batchKeys = append(batchKeys, keystore.CardKeys{ICCID: iccid, Line: line, Keysets: importKeysets(keystore.SCP80Set(byte(kvn), prof.kicAlg, prof.kidAlg, kic, kid, kek))})
		if len(batch) >= batchSize {
			if err := flush(); err != nil {
				a.fail(c, err)
				return
			}
		}
	}
	if err := flush(); err != nil {
		a.fail(c, err)
		return
	}
	if skipped > 0 && len(details) < maxImportErrors {
		details = append(details, fmt.Sprintf("%d card(s) skipped: the ICCID or MSISDN already exists", skipped))
	}
	single(c, http.StatusOK, gin.H{"created": created, "skipped": skipped, "errors": errCount, "details": details})
}

func (a *API) exportCards(c *gin.Context) {
	ctx := c.Request.Context()
	c.Header("Content-Type", "text/csv; charset=utf-8")
	c.Header("Content-Disposition", "attachment; filename=cards.csv")
	w := csv.NewWriter(c.Writer)
	defer w.Flush()
	if err := w.Write([]string{"iccid", "imsi", "msisdn", "profile_name", "kvn", "status", "created_at"}); err != nil {
		return
	}
	var last time.Time
	var lastID uuid.UUID
	for {
		views, err := a.cardViews(ctx, "WHERE (c.created_at, c.id) > (?, ?) ORDER BY c.created_at, c.id LIMIT 1000", last, lastID)
		if err != nil {
			a.logger.Error("export cards", zap.Error(err))
			return
		}
		for _, v := range views {
			if err := w.Write([]string{v.ICCID, v.IMSI, v.MSISDN, v.ProfileName, strconv.Itoa(v.KVN), v.Status, v.CreatedAt.Format(time.RFC3339)}); err != nil {
				return
			}
		}
		if len(views) < 1000 {
			return
		}
		last, lastID = views[len(views)-1].CreatedAt, views[len(views)-1].ID
	}
}

// importKeysets groups clear keys by KVN for an import batch.
func importKeysets(keys []keystore.KeyValue) []keystore.Keyset {
	var out []keystore.Keyset
	for _, k := range keys {
		i := slices.IndexFunc(out, func(ks keystore.Keyset) bool { return ks.KVN == int(k.KVN) })
		if i < 0 {
			out = append(out, keystore.Keyset{KVN: int(k.KVN)})
			i = len(out) - 1
		}
		out[i].Keys = append(out[i].Keys, keystore.Key{KID: int(k.KID), Type: k.Type, Algorithm: k.Algorithm, Value: k.Value})
	}
	return out
}
