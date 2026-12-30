package controlplane

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"ota-platform/internal/db"
	"ota-platform/internal/keyrotation"
	"ota-platform/internal/keystore"
	"ota-platform/pkg/persofile"
)

// Card import (POST /api/v1/cards/import): registers the cards of a file read
// by pkg/persofile, each with its profile and OTA keys. The good cards of a
// file are registered, the others are reported by line.

const (
	maxImportErrors   = 200
	maxImportPreview  = 20
	cardImportBatch   = 5000
	cardImportColumns = "iccid, imsi, msisdn, profile_name, kic and kid"
)

// cardImportResult is the answer. In a dry run nothing is stored: Created and
// Skipped are what the import would do.
type cardImportResult struct {
	DryRun   bool              `json:"dry_run"`
	Cards    int               `json:"cards"`   // in the file
	Created  int               `json:"created"` // registered
	Skipped  int               `json:"skipped"` // the ICCID or MSISDN exists
	Errors   int               `json:"errors"`  // cards with problems
	Details  []string          `json:"details"`
	Warnings []string          `json:"warnings"`
	Preview  []cardImportEntry `json:"preview"` // the first cards without problems
}

type cardImportEntry struct {
	Line        int    `json:"line"`
	ICCID       string `json:"iccid"`
	IMSI        string `json:"imsi"`
	MSISDN      string `json:"msisdn"`
	ProfileName string `json:"profile_name"`
}

// importProfile is what a card's keys are checked against.
type importProfile struct {
	id             uuid.UUID
	kic, kid       []string // algorithms of all its applications
	kicAlg, kidAlg string   // the key store's algorithm, "" without applications
}

func (a *API) importProfile(ctx context.Context, name string) (*importProfile, error) {
	var prof db.Profile
	if err := a.db.WithContext(ctx).Where("name = ?", name).Limit(1).Find(&prof).Error; err != nil {
		return nil, err
	}
	if prof.ID == uuid.Nil {
		return nil, nil
	}
	p := &importProfile{id: prof.ID}
	var err error
	if p.kic, p.kid, err = a.profileAlgos(ctx, prof.ID); err != nil {
		return nil, err
	}
	p.kicAlg, p.kidAlg, err = keystore.ProfileAlgorithms(ctx, a.db, prof.ID)
	return p, err
}

func (a *API) importCards(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxKeyFileBytes+1<<20)
	fh, err := c.FormFile("file")
	if err != nil {
		a.fail(c, errBadRequest("Send the card file as the multipart field \"file\" (at most 64 MiB)."))
		return
	}
	f, err := fh.Open()
	if err != nil {
		a.fail(c, err)
		return
	}
	file, err := persofile.Parse(f, persofile.Options{
		LuhnWarnOnly: true,
		SharedIMSI:   true,
		// The API's name for the KIK. In vendor files a KEK can be another key.
		Mapping: persofile.Mapping{"KEK": {Kind: persofile.KindKIK, KVN: 1, Implicit: true}},
	})
	_ = f.Close()
	if err != nil {
		a.fail(c, errInvalid("The file could not be read: %v", err))
		return
	}
	defer file.Wipe()

	type problem struct {
		line int
		text string
	}
	var problems []problem
	res := cardImportResult{DryRun: c.PostForm("dry_run") == "true", Cards: file.Rejected + len(file.Records), Errors: file.Rejected,
		Details: []string{}, Warnings: []string{}, Preview: []cardImportEntry{}}
	var fileErrors []string
	for _, is := range file.Issues {
		text := is.Message
		if is.Field != "" {
			text = is.Field + ": " + text
		}
		switch {
		case is.Severity != persofile.SevError:
			if is.Line > 0 {
				text = fmt.Sprintf("line %d: %s", is.Line, text)
			}
			if len(res.Warnings) < maxImportErrors {
				res.Warnings = append(res.Warnings, text)
			}
		case is.Line == 0:
			fileErrors = append(fileErrors, text)
		default:
			problems = append(problems, problem{is.Line, text})
		}
	}
	if skipped := skippedSecrets(file); len(skipped) > 0 {
		res.Warnings = append(res.Warnings, "in the file but not kept: "+strings.Join(skipped, ", "))
	}
	var missing []string
	for _, col := range []struct {
		kind persofile.Kind
		name string
	}{{persofile.KindICCID, "iccid"}, {persofile.KindIMSI, "imsi"}, {persofile.KindMSISDN, "msisdn"},
		{persofile.KindProfile, "profile_name"}, {persofile.KindKIc, "kic"}, {persofile.KindKID, "kid"}} {
		if !file.Has(col.kind) {
			missing = append(missing, col.name)
		}
	}
	if len(missing) > 0 {
		a.fail(c, errInvalid("The file needs the columns %s (missing %s).", cardImportColumns, strings.Join(missing, ", ")))
		return
	}
	if len(fileErrors) > 0 {
		a.fail(c, errInvalid("The file was rejected and nothing was stored: %s.", strings.Join(fileErrors, "; ")))
		return
	}

	ctx := c.Request.Context()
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

	profiles := map[string]*importProfile{}
	cards := make([]db.Card, 0, cardImportBatch)
	keys := keystore.ImportBatch{Source: "cards-import", CreatedBy: currentPrincipal(c).actor()}
	defer func() { wipeBatch(&keys) }()
	flush := func() error {
		if len(cards) == 0 {
			return nil
		}
		created, err := a.storeCards(ctx, conn, cards, keys, res.DryRun)
		if err != nil {
			return err
		}
		res.Created += created
		res.Skipped += len(cards) - created
		wipeBatch(&keys)
		cards, keys.Cards = cards[:0], nil
		return nil
	}
	for i := range file.Records {
		r := &file.Records[i]
		prof, seen := profiles[r.Profile]
		if !seen && r.Profile != "" {
			if prof, err = a.importProfile(ctx, r.Profile); err != nil {
				a.fail(c, err)
				return
			}
			profiles[r.Profile] = prof
		}
		card, ck, err := cardFromRecord(r, prof)
		if err != nil {
			res.Errors++
			problems = append(problems, problem{r.Line, err.Error()})
			continue
		}
		if len(res.Preview) < maxImportPreview {
			res.Preview = append(res.Preview, cardImportEntry{r.Line, card.ICCID, card.IMSI, card.MSISDN, r.Profile})
		}
		cards, keys.Cards = append(cards, card), append(keys.Cards, ck)
		if len(cards) == cardImportBatch {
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

	slices.SortStableFunc(problems, func(a, b problem) int { return cmp.Compare(a.line, b.line) })
	for _, p := range problems[:min(len(problems), maxImportErrors)] {
		res.Details = append(res.Details, fmt.Sprintf("line %d: %s", p.line, p.text))
	}
	verb := "Imported"
	if res.DryRun {
		verb = "Checked"
	}
	auditObject(c, "card", "", fmt.Sprintf("%s card file %s: %d new, %d known, %d with problems", verb, filepath.Base(fh.Filename),
		res.Created, res.Skipped, res.Errors))
	single(c, http.StatusOK, res)
}

// cardFromRecord makes the card and its key store entry (copies of the keys)
// from a card of the file, or says what is wrong with it.
func cardFromRecord(r *persofile.Record, prof *importProfile) (db.Card, keystore.CardKeys, error) {
	none := func(format string, args ...any) (db.Card, keystore.CardKeys, error) {
		return db.Card{}, keystore.CardKeys{}, fmt.Errorf(format, args...)
	}
	switch {
	case r.IMSI == "":
		return none("imsi: missing")
	case r.MSISDN == "":
		return none("msisdn: missing")
	case r.Profile == "":
		return none("profile_name: missing")
	case prof == nil:
		return none("no profile named %q", r.Profile)
	}
	// One OTA key set: the one the engine uses with the card.
	var ks *persofile.KeySet
	for i := range r.KeySets {
		s := &r.KeySets[i]
		if len(s.KIc) == 0 && len(s.KID) == 0 && len(s.KIK) == 0 {
			continue
		}
		if ks != nil {
			return none("key sets %d and %d: a new card takes one; add the others with the key import", ks.KVN, s.KVN)
		}
		ks = s
	}
	switch {
	case ks == nil || len(ks.KIc) == 0:
		return none("kic: missing")
	case len(ks.KID) == 0:
		return none("kid: missing")
	case ks.KVN > keyrotation.MaxKVN:
		return none("kvn must be the card's OTA key set, 1–%d", keyrotation.MaxKVN)
	}
	if err := checkKey("kic", ks.KIc, prof.kic); err != nil {
		return none("%v", err)
	}
	if err := checkKey("kid", ks.KID, prof.kid); err != nil {
		return none("%v", err)
	}
	var kik []byte
	if len(ks.KIK) > 0 {
		if err := checkKey("kek", ks.KIK, prof.kic); err != nil {
			return none("%v", err)
		}
		kik = slices.Clone([]byte(ks.KIK))
	}
	kicAlg, err := importAlg("kic", ks.KIcAlg, prof.kicAlg)
	if err != nil {
		return none("%v", err)
	}
	kidAlg, err := importAlg("kid", ks.KIDAlg, prof.kidAlg)
	if err != nil {
		return none("%v", err)
	}
	iccid := r.ICCID
	if r.ICCIDFiller {
		iccid += "F"
	}
	if !reICCID.MatchString(iccid) {
		return none("iccid: %d characters; at most 20 with the trailing F", len(iccid))
	}
	card := db.Card{ID: uuid.New(), ICCID: iccid, IMSI: r.IMSI, MSISDN: r.MSISDN, ProfileID: prof.id, Status: "active", KVN: int16(ks.KVN)}
	sets := importKeysets(keystore.SCP80Set(byte(ks.KVN), kicAlg, kidAlg, slices.Clone([]byte(ks.KIc)), slices.Clone([]byte(ks.KID)), kik))
	return card, keystore.CardKeys{ICCID: iccid, Line: r.Line, Keysets: append(sets, scp81Keysets(r)...)}, nil
}

// importAlg is the algorithm of a key: the profile's, which the file must not
// contradict, or the file's when the profile has no applications yet.
func importAlg(name, fileAlg, profileAlg string) (string, error) {
	alg, ok := storeAlg(fileAlg, profileAlg)
	if ok && profileAlg != "" && alg != profileAlg {
		return "", fmt.Errorf("%s: the file says %s, the profile's applications use %s", name, alg, profileAlg)
	}
	return alg, nil
}

// storeCards registers a batch of cards with their keys and returns how many
// are new. A dry run only counts them.
func (a *API) storeCards(ctx context.Context, conn *sql.Conn, cards []db.Card, keys keystore.ImportBatch, dryRun bool) (int, error) {
	if dryRun {
		iccids, msisdns := make([]string, len(cards)), make([]string, len(cards))
		for i, card := range cards {
			iccids[i], msisdns[i] = card.ICCID, card.MSISDN
		}
		var known []struct {
			ICCID  string `gorm:"column:iccid"`
			MSISDN string `gorm:"column:msisdn"`
		}
		if err := a.db.WithContext(ctx).Raw(`SELECT iccid, msisdn FROM cards WHERE iccid = ANY(?::text[]) OR msisdn = ANY(?::text[])`,
			"{"+strings.Join(iccids, ",")+"}", "{"+strings.Join(msisdns, ",")+"}").Scan(&known).Error; err != nil {
			return 0, err
		}
		taken := make(map[string]bool, 2*len(known))
		for _, k := range known {
			taken["i"+k.ICCID], taken["m"+k.MSISDN] = true, true
		}
		n := 0
		for _, card := range cards {
			if !taken["i"+card.ICCID] && !taken["m"+card.MSISDN] {
				n++
			}
		}
		return n, nil
	}
	// The cards go in by COPY (known ones skipped), then the keys of the new
	// ones to the key store.
	ins, err := db.BulkInsertCards(ctx, conn, cards)
	if err != nil {
		return 0, err
	}
	if len(ins.InsertedIDs) == 0 {
		return 0, nil
	}
	inserted := make(map[uuid.UUID]bool, len(ins.InsertedIDs))
	for _, id := range ins.InsertedIDs {
		inserted[id] = true
	}
	all := keys.Cards
	keys.Cards = make([]keystore.CardKeys, 0, len(inserted))
	for i, card := range cards {
		if inserted[card.ID] {
			keys.Cards = append(keys.Cards, all[i])
		}
	}
	if _, err := a.keys.ImportCards(ctx, keys, keystore.ImportOptions{Mode: keystore.ModeUpsert}); err != nil {
		return 0, fmt.Errorf("store card keys: %w", err)
	}
	return len(inserted), nil
}
