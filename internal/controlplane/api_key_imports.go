package controlplane

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"ota-platform/internal/keystore"
)

// Key import request (POST /api/v1/key-imports). Key values are hex, in
// clear (lab/test keys) or under a named transport key; they are never
// returned or logged.
type keyImportRequest struct {
	Source    string          `json:"source"`
	Mode      string          `json:"mode"`
	VerifyKCV bool            `json:"verify_kcv"`
	DryRun    bool            `json:"dry_run"`
	Cards     []keyImportCard `json:"cards"`
}

type keyImportCard struct {
	ICCID   string            `json:"iccid"`
	IMSI    string            `json:"imsi"`
	Line    int               `json:"line"`
	Keysets []keyImportKeyset `json:"keysets"`
}

type keyImportKeyset struct {
	KVN    int            `json:"kvn"`
	Status string         `json:"status"`
	Keys   []keyImportKey `json:"keys"`
}

type keyImportKey struct {
	KID       int                 `json:"kid"`
	Type      string              `json:"type"`
	Usage     string              `json:"usage"`
	Algorithm string              `json:"algorithm"`
	Value     string              `json:"value"`
	Wrapped   *keyImportTransport `json:"wrapped"`
	KCV       string              `json:"kcv"`
	KCVMethod string              `json:"kcv_method"`
	Line      int                 `json:"line"`
}

type keyImportTransport struct {
	TransportKey string `json:"transport_key"`
	Alg          string `json:"alg"`
	Ciphertext   string `json:"ciphertext"`
}

const maxImportCards = 100000

func keyName(c *gin.Context) string { return currentPrincipal(c).Name }

// importKeys loads card keys in one transaction: 201 with the result, 200
// for a dry run, 422 with every problem by line (nothing written).
func (a *API) importKeys(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 64<<20)
	var req keyImportRequest
	if err := bindJSON(c, &req); err != nil {
		a.fail(c, err)
		return
	}
	if strings.TrimSpace(req.Source) == "" {
		a.fail(c, errInvalid("source is required (the file or system the keys come from)."))
		return
	}
	if len(req.Cards) == 0 || len(req.Cards) > maxImportCards {
		a.fail(c, errInvalid("cards must hold 1 to %d cards.", maxImportCards))
		return
	}
	mode := keystore.ImportMode(req.Mode)
	if req.Mode == "" {
		mode = keystore.ModeInsertOnly
	}
	if mode != keystore.ModeInsertOnly && mode != keystore.ModeUpsert {
		a.fail(c, errInvalid("mode must be insert-only or upsert."))
		return
	}
	batch, problems := buildImportBatch(req)
	defer wipeBatch(&batch)
	batch.CreatedBy = keyName(c)
	if len(problems) > 0 {
		rejectImport(c, len(problems), problems)
		return
	}
	res, err := a.keys.ImportCards(c.Request.Context(), batch, keystore.ImportOptions{Mode: mode, VerifyKCV: req.VerifyKCV, DryRun: req.DryRun})
	if errors.Is(err, keystore.ErrImportRejected) {
		rejectImport(c, res.ErrorCount, res.Errors)
		return
	}
	if err != nil {
		a.fail(c, err)
		return
	}
	status := http.StatusCreated
	if req.DryRun {
		status = http.StatusOK
	}
	single(c, status, res)
}

func rejectImport(c *gin.Context, count int, problems []keystore.ImportError) {
	if len(problems) > keystore.MaxImportErrors {
		problems = problems[:keystore.MaxImportErrors]
	}
	c.AbortWithStatusJSON(http.StatusUnprocessableEntity, gin.H{
		"error":       fmt.Sprintf("The import was rejected and nothing was stored: %d problem(s).", count),
		"error_count": count,
		"details":     problems,
	})
}

// buildImportBatch decodes the hex fields; problems carry the line.
func buildImportBatch(req keyImportRequest) (keystore.ImportBatch, []keystore.ImportError) {
	b := keystore.ImportBatch{Source: strings.TrimSpace(req.Source), Cards: make([]keystore.CardKeys, len(req.Cards))}
	var problems []keystore.ImportError
	for i, rc := range req.Cards {
		line := rc.Line
		if line == 0 {
			line = i + 1
		}
		ck := keystore.CardKeys{ICCID: rc.ICCID, IMSI: rc.IMSI, Line: line}
		for _, rs := range rc.Keysets {
			ks := keystore.Keyset{KVN: rs.KVN, Status: rs.Status}
			for _, rk := range rs.Keys {
				kl := rk.Line
				if kl == 0 {
					kl = line
				}
				bad := func(msg string) {
					problems = append(problems, keystore.ImportError{Line: kl, ICCID: rc.ICCID, KVN: rs.KVN, KID: rk.KID, Message: msg})
				}
				k := keystore.Key{KID: rk.KID, Type: rk.Type, Usage: rk.Usage, Algorithm: rk.Algorithm, KCVMethod: rk.KCVMethod, Line: kl}
				var err error
				if rk.Value != "" {
					if k.Value, err = parseHex(rk.Value); err != nil || len(k.Value) == 0 {
						bad("value is not hex")
						continue
					}
				}
				if rk.Wrapped != nil {
					ct, err := parseHex(rk.Wrapped.Ciphertext)
					if err != nil || len(ct) == 0 {
						bad("wrapped.ciphertext is not hex")
						continue
					}
					k.Wrapped = &keystore.TransportWrapped{TransportKeyRef: rk.Wrapped.TransportKey, Alg: rk.Wrapped.Alg, Ciphertext: ct}
				}
				if rk.KCV != "" {
					if k.KCV, err = parseHex(rk.KCV); err != nil {
						bad("kcv is not hex")
						continue
					}
				}
				ks.Keys = append(ks.Keys, k)
			}
			ck.Keysets = append(ck.Keysets, ks)
		}
		b.Cards[i] = ck
	}
	return b, problems
}

func wipeBatch(b *keystore.ImportBatch) {
	for _, c := range b.Cards {
		for _, ks := range c.Keysets {
			for _, k := range ks.Keys {
				clear(k.Value)
			}
		}
	}
}

type keyImportBatchView struct {
	ID        uuid.UUID `json:"id"`
	Source    string    `json:"source"`
	Mode      string    `json:"mode"`
	VerifyKCV bool      `json:"verify_kcv"`
	Cards     int       `json:"cards"`
	Keys      int       `json:"keys"`
	CreatedBy *string   `json:"created_by"`
	CreatedAt time.Time `json:"created_at"`
}

func (a *API) listKeyImports(c *gin.Context) {
	p, err := paging(c)
	if err != nil {
		a.fail(c, err)
		return
	}
	ctx := c.Request.Context()
	var total int64
	if err := a.db.WithContext(ctx).Raw(`SELECT count(*) FROM key_import_batches`).Scan(&total).Error; err != nil {
		a.fail(c, err)
		return
	}
	var rows []keyImportBatchView
	if err := a.db.WithContext(ctx).Raw(`SELECT id, source, mode, verify_kcv, cards, keys, created_by, created_at
		FROM key_import_batches ORDER BY created_at DESC LIMIT ? OFFSET ?`, p.Size, p.offset()).Scan(&rows).Error; err != nil {
		a.fail(c, err)
		return
	}
	listResponse(c, rows, total, p)
}

// getCardKeys lists a card's keys: metadata and KCVs, never values.
func (a *API) getCardKeys(c *gin.Context) {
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
	infos, err := a.keys.Infos(ctx, nil, id)
	if err != nil {
		a.fail(c, err)
		return
	}
	single(c, http.StatusOK, infos)
}
