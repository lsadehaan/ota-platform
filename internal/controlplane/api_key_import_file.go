package controlplane

import (
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"slices"
	"strings"

	"github.com/gin-gonic/gin"

	"ota-platform/internal/keystore"
	"ota-platform/pkg/persofile"
)

// Key file import (POST /api/v1/key-imports/file): the card vendor's perso
// or key file as it is (.out, CSV, key file with a KVN column), read by
// pkg/persofile. The OTA keys (KIc, KID, KIK per key set; SCP81 PSK and DEK)
// go to the key store in one transaction; other secrets in the file (Ki,
// OPc, PINs) are not kept. Nothing in the response or the audit trail carries
// a key value: cards and keys are reported by count, ICCID and KCV only.

const maxKeyFileBytes = 64 << 20

// keyFileIssue is a problem found in the file, by line.
type keyFileIssue struct {
	Line     int    `json:"line,omitempty"`
	Severity string `json:"severity"`
	Field    string `json:"field,omitempty"`
	Message  string `json:"message"`
}

// keyFileSummary describes the file as read.
type keyFileSummary struct {
	Name     string         `json:"name"`
	Format   string         `json:"format"`
	Cards    int            `json:"cards"`
	KeySets  int            `json:"key_sets"`
	Keys     int            `json:"keys"`
	Warnings []keyFileIssue `json:"warnings"`
	Skipped  []string       `json:"skipped"` // secrets in the file the key store does not keep
}

const maxIssuesShown = 200

func (a *API) importKeyFile(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxKeyFileBytes+1<<20)
	fh, err := c.FormFile("file")
	if err != nil {
		a.fail(c, errBadRequest("Send the key file as multipart field \"file\" (at most 64 MiB)."))
		return
	}
	mode := keystore.ImportMode(c.DefaultPostForm("mode", string(keystore.ModeInsertOnly)))
	if mode != keystore.ModeInsertOnly && mode != keystore.ModeUpsert {
		a.fail(c, errInvalid("mode must be insert-only or upsert."))
		return
	}
	dryRun := c.PostForm("dry_run") == "true"
	defaultAlg := c.PostForm("algorithm")
	if defaultAlg != "" && defaultAlg != keystore.AlgAES && defaultAlg != keystore.AlgDES {
		a.fail(c, errInvalid("algorithm must be aes or des (used for key sets whose algorithm the file does not give)."))
		return
	}
	opts := persofile.Options{LuhnWarnOnly: true}
	// The transport key is entered for this import only: it is never stored,
	// logged or recorded.
	if spec := strings.TrimSpace(c.PostForm("transport_key")); spec != "" {
		tk, err := persofile.ParseTransportKey(spec)
		if err != nil {
			a.fail(c, errInvalid("transport_key: %v", err))
			return
		}
		defer tk.Wipe()
		opts.TransportKeys = []*persofile.TransportKey{tk}
	}

	name := filepath.Base(fh.Filename)
	f, err := fh.Open()
	if err != nil {
		a.fail(c, err)
		return
	}
	file, err := persofile.Parse(f, opts)
	_ = f.Close()
	if err != nil {
		a.fail(c, errInvalid("The file could not be read: %v", err))
		return
	}
	defer file.Wipe()

	summary := keyFileSummary{Name: name, Format: file.Format, Cards: len(file.Records), Warnings: []keyFileIssue{}, Skipped: skippedSecrets(file)}
	var errs []keyFileIssue
	for _, is := range file.Issues {
		ki := keyFileIssue{Line: is.Line, Severity: is.Severity, Field: is.Field, Message: is.Message}
		if is.Severity == persofile.SevError {
			errs = append(errs, ki)
		} else if len(summary.Warnings) < maxIssuesShown {
			summary.Warnings = append(summary.Warnings, ki)
		}
	}
	if len(errs) > 0 || len(file.Records) == 0 {
		if len(file.Records) == 0 && len(errs) == 0 {
			errs = append(errs, keyFileIssue{Severity: persofile.SevError, Message: "The file holds no cards."})
		}
		n := len(errs)
		if n > maxIssuesShown {
			errs = errs[:maxIssuesShown]
		}
		auditObject(c, "key_import", "", fmt.Sprintf("Key file %s rejected: %d problem(s)", name, n))
		c.AbortWithStatusJSON(http.StatusUnprocessableEntity, gin.H{
			"error":       fmt.Sprintf("The file was rejected and nothing was stored: %d problem(s).", n),
			"error_count": n,
			"details":     errs,
			"file":        summary,
		})
		return
	}
	if len(file.Records) > maxImportCards {
		a.fail(c, errInvalid("The file holds %d cards; one import takes at most %d.", len(file.Records), maxImportCards))
		return
	}

	batch, problems := keyFileBatch(file, defaultAlg)
	defer wipeBatch(&batch)
	batch.Source = name
	batch.CreatedBy = currentPrincipal(c).actor()
	for _, ck := range batch.Cards {
		for _, ks := range ck.Keysets {
			summary.KeySets++
			summary.Keys += len(ks.Keys)
		}
	}
	if len(problems) > 0 {
		auditObject(c, "key_import", "", fmt.Sprintf("Key file %s rejected: %d problem(s)", name, len(problems)))
		rejectImport(c, len(problems), problems)
		return
	}
	res, err := a.keys.ImportCards(c.Request.Context(), batch, keystore.ImportOptions{Mode: mode, DryRun: dryRun})
	if errors.Is(err, keystore.ErrImportRejected) {
		auditObject(c, "key_import", "", fmt.Sprintf("Key file %s rejected: %d problem(s)", name, res.ErrorCount))
		rejectImport(c, res.ErrorCount, res.Errors)
		return
	}
	if err != nil {
		a.fail(c, err)
		return
	}
	verb := "Loaded"
	status := http.StatusCreated
	if dryRun {
		verb, status = "Checked", http.StatusOK
	}
	auditObject(c, "key_import", res.BatchID, fmt.Sprintf("%s key file %s: %d cards, %d keys (%s)", verb, name, res.Cards, res.Keys, mode))
	auditDetails(c, map[string]any{"file": name, "format": file.Format, "cards": res.Cards, "keys": res.Keys,
		"inserted": res.Inserted, "updated": res.Updated, "mode": string(mode), "dry_run": dryRun})
	c.JSON(status, gin.H{"data": gin.H{"result": res, "file": summary}})
}

// keyFileBatch turns the file's cards into a key store batch: per OTA key
// set KIc (KID 1), KID (2) and KIK (3); per SCP81 key set the PSK (KID 1)
// and DEK (KID 2). The values are copies; the caller wipes the batch.
func keyFileBatch(file *persofile.File, defaultAlg string) (keystore.ImportBatch, []keystore.ImportError) {
	var b keystore.ImportBatch
	var problems []keystore.ImportError
	for _, r := range file.Records {
		ck := keystore.CardKeys{ICCID: r.ICCID, IMSI: r.IMSI, Line: r.Line}
		for _, ks := range r.KeySets {
			out := keystore.Keyset{KVN: ks.KVN}
			add := func(kid int, typ string, alg string, v persofile.Secret) {
				if len(v) == 0 {
					return
				}
				a, ok := storeAlg(alg, defaultAlg)
				if !ok {
					problems = append(problems, keystore.ImportError{Line: r.Line, ICCID: r.ICCID, KVN: ks.KVN, KID: kid,
						Message: "the file does not give the key algorithm; choose one for the import"})
					return
				}
				out.Keys = append(out.Keys, keystore.Key{KID: kid, Type: typ, Algorithm: a, Value: slices.Clone([]byte(v)), Line: r.Line})
			}
			add(keystore.KIDKIc, keystore.TypeKIc, ks.KIcAlg, ks.KIc)
			add(keystore.KIDKID, keystore.TypeKID, firstNonEmpty(ks.KIDAlg, ks.KIcAlg), ks.KID)
			add(keystore.KIDKIK, keystore.TypeKIK, firstNonEmpty(ks.KIcAlg, ks.KIDAlg), ks.KIK)
			if len(out.Keys) > 0 {
				ck.Keysets = append(ck.Keysets, out)
			}
		}
		ck.Keysets = append(ck.Keysets, scp81Keysets(&r)...)
		if len(ck.Keysets) == 0 {
			problems = append(problems, keystore.ImportError{Line: r.Line, ICCID: r.ICCID, Message: "no OTA keys for this card in the file"})
			continue
		}
		b.Cards = append(b.Cards, ck)
	}
	return b, problems
}

// scp81Keysets are the card's SCP81 key sets with copies of the PSK (KID 1)
// and the DEK (KID 2).
func scp81Keysets(r *persofile.Record) []keystore.Keyset {
	var sets []keystore.Keyset
	for _, p := range r.SCP81 {
		out := keystore.Keyset{KVN: p.KVN}
		if len(p.PSK) > 0 {
			out.Keys = append(out.Keys, keystore.Key{KID: 1, Type: keystore.TypePSK, Value: slices.Clone([]byte(p.PSK)), Line: r.Line})
		}
		if len(p.DEK) > 0 {
			out.Keys = append(out.Keys, keystore.Key{KID: 2, Type: keystore.TypeDEK, Value: slices.Clone([]byte(p.DEK)), Line: r.Line})
		}
		if len(out.Keys) > 0 {
			sets = append(sets, out)
		}
	}
	return sets
}

// storeAlg maps the file's algorithm (aes, 3des, des) to the key store's.
func storeAlg(fileAlg, fallback string) (string, bool) {
	switch strings.ToLower(fileAlg) {
	case "aes":
		return keystore.AlgAES, true
	case "3des", "des", "tdes":
		return keystore.AlgDES, true
	case "":
		return fallback, fallback != ""
	}
	return "", false
}

func firstNonEmpty(s ...string) string {
	for _, v := range s {
		if v != "" {
			return v
		}
	}
	return ""
}

// skippedSecrets names the secrets in the file that are not OTA keys.
func skippedSecrets(file *persofile.File) []string {
	seen := map[string]bool{}
	for _, r := range file.Records {
		for name, present := range map[string]bool{
			"Ki": len(r.Ki) > 0, "OPc": len(r.OPc) > 0, "OP": len(r.OP) > 0,
			"PIN and PUK codes": r.PIN1 != "" || r.PUK1 != "" || r.PIN2 != "" || r.PUK2 != "",
			"ADM codes":         r.ADM1 != "" || r.ADM2 != "",
		} {
			if present {
				seen[name] = true
			}
		}
	}
	out := make([]string, 0, len(seen))
	for _, n := range []string{"Ki", "OPc", "OP", "PIN and PUK codes", "ADM codes"} {
		if seen[n] {
			out = append(out, n)
		}
	}
	return out
}
