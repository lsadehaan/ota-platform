package controlplane

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"gorm.io/gorm"

	"ota-platform/internal/db"
)

type scriptView struct {
	ID           uuid.UUID `json:"id"`
	Name         string    `json:"name"`
	Description  *string   `json:"description"`
	TargetTAR    string    `json:"target_tar"`
	Commands     string    `json:"commands"`
	CommandCount int       `json:"command_count"`
	Version      int       `json:"version"`
	UpdatedBy    *string   `json:"updated_by"`
	CreatedAt    time.Time `json:"created_at"`
	UpdatedAt    time.Time `json:"updated_at"`
}

func newScriptView(s db.Script) scriptView {
	return scriptView{ID: s.ID, Name: s.Name, Description: s.Description, TargetTAR: s.TargetTAR, Commands: s.Commands,
		CommandCount: s.CommandCount, Version: s.Version, UpdatedBy: s.UpdatedBy, CreatedAt: s.CreatedAt.UTC(), UpdatedAt: s.UpdatedAt.UTC()}
}

// saveScript writes the script and its version row in one transaction.
func (a *API) saveScript(c *gin.Context, s *db.Script, create bool) error {
	actor := currentPrincipal(c).actor()
	s.UpdatedBy = &actor
	return a.db.WithContext(c.Request.Context()).Transaction(func(tx *gorm.DB) error {
		if create {
			s.Version = 1
			if err := tx.Create(s).Error; err != nil {
				return err
			}
		} else {
			s.Version++
			if err := tx.Save(s).Error; err != nil {
				return err
			}
		}
		return tx.Create(&db.ScriptVersion{ScriptID: s.ID, Version: s.Version, Name: s.Name, Description: s.Description,
			TargetTAR: s.TargetTAR, Commands: s.Commands, SavedBy: &actor, SavedAt: s.UpdatedAt}).Error
	})
}

// listScriptVersions: GET /scripts/:id/versions, newest first.
func (a *API) listScriptVersions(c *gin.Context) {
	s, err := a.loadScript(c)
	if err != nil {
		a.fail(c, err)
		return
	}
	versions := []db.ScriptVersion{}
	if err := a.db.WithContext(c.Request.Context()).Where("script_id = ?", s.ID).Order("version DESC").Find(&versions).Error; err != nil {
		a.fail(c, err)
		return
	}
	for i := range versions {
		versions[i].SavedAt = versions[i].SavedAt.UTC()
	}
	single(c, http.StatusOK, versions)
}

type scriptFields struct {
	Name        *string `json:"name"`
	Description *string `json:"description"`
	TargetTAR   *string `json:"target_tar"`
	Commands    *string `json:"commands"`
}

// countCommands counts the non-empty lines of a script, one command per line.
func countCommands(commands string) int {
	n := 0
	for _, line := range strings.Split(commands, "\n") {
		if strings.TrimSpace(line) != "" {
			n++
		}
	}
	return n
}

func applyScript(s *db.Script, f scriptFields, create bool) error {
	if create && (f.Name == nil || f.TargetTAR == nil || f.Commands == nil) {
		return errInvalid("name, target_tar and commands are required.")
	}
	if f.Name != nil {
		s.Name = strings.TrimSpace(*f.Name)
		if s.Name == "" {
			return errInvalid("Give the script a name.")
		}
	}
	if f.Description != nil {
		s.Description = f.Description
	}
	if f.TargetTAR != nil {
		tar, err := parseTAR(*f.TargetTAR)
		if err != nil {
			return err
		}
		s.TargetTAR = lowerHex(tar)
	}
	if f.Commands != nil {
		s.Commands = *f.Commands
		s.CommandCount = countCommands(*f.Commands)
		if s.CommandCount == 0 {
			return errInvalid("The script has no commands.")
		}
	}
	return nil
}

func (a *API) loadScript(c *gin.Context) (db.Script, error) {
	var s db.Script
	id, err := pathUUID(c, "id")
	if err != nil {
		return s, err
	}
	if err := a.db.WithContext(c.Request.Context()).First(&s, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return s, errNotFound("No script with this ID.")
		}
		return s, err
	}
	return s, nil
}

func (a *API) listScripts(c *gin.Context) {
	p, err := paging(c)
	if err != nil {
		a.fail(c, err)
		return
	}
	q := a.db.WithContext(c.Request.Context()).Model(&db.Script{})
	if search := strings.TrimSpace(c.Query("search")); search != "" {
		q = q.Where("name ILIKE ?", "%"+escapeLike(search)+"%")
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		a.fail(c, err)
		return
	}
	var scripts []db.Script
	if err := q.Order("created_at DESC").Offset(p.offset()).Limit(p.Size).Find(&scripts).Error; err != nil {
		a.fail(c, err)
		return
	}
	out := make([]scriptView, 0, len(scripts))
	for _, s := range scripts {
		out = append(out, newScriptView(s))
	}
	listResponse(c, out, total, p)
}

func (a *API) createScript(c *gin.Context) {
	var req scriptFields
	if err := bindJSON(c, &req); err != nil {
		a.fail(c, err)
		return
	}
	s := db.Script{ID: uuid.New()}
	if err := applyScript(&s, req, true); err != nil {
		a.fail(c, err)
		return
	}
	if err := a.saveScript(c, &s, true); err != nil {
		a.fail(c, err)
		return
	}
	auditObject(c, "script", s.ID.String(), "Script "+s.Name+" version 1")
	single(c, http.StatusCreated, newScriptView(s))
}

func (a *API) getScript(c *gin.Context) {
	s, err := a.loadScript(c)
	if err != nil {
		a.fail(c, err)
		return
	}
	single(c, http.StatusOK, newScriptView(s))
}

func (a *API) updateScript(c *gin.Context) {
	s, err := a.loadScript(c)
	if err != nil {
		a.fail(c, err)
		return
	}
	var req scriptFields
	if err := bindJSON(c, &req); err != nil {
		a.fail(c, err)
		return
	}
	if err := applyScript(&s, req, false); err != nil {
		a.fail(c, err)
		return
	}
	if err := a.saveScript(c, &s, false); err != nil {
		a.fail(c, err)
		return
	}
	auditObject(c, "script", s.ID.String(), "Script "+s.Name+" version "+strconv.Itoa(s.Version))
	single(c, http.StatusOK, newScriptView(s))
}

func (a *API) deleteScript(c *gin.Context) {
	s, err := a.loadScript(c)
	if err != nil {
		a.fail(c, err)
		return
	}
	ctx := c.Request.Context()
	var n int64
	if err := a.db.WithContext(ctx).Model(&db.Campaign{}).Where("script_id = ?", s.ID).Count(&n).Error; err != nil {
		a.fail(c, err)
		return
	}
	if n > 0 {
		a.fail(c, errConflict("Campaigns use this script."))
		return
	}
	if err := a.db.WithContext(ctx).Delete(&db.Script{}, "id = ?", s.ID).Error; err != nil {
		a.fail(c, err)
		return
	}
	single(c, http.StatusOK, gin.H{"id": s.ID})
}
