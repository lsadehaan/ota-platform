package controlplane

import (
	"ota-platform/internal/scp81"

	"errors"
	"net/http"

	"github.com/gin-gonic/gin"

	"ota-platform/pkg/rfm"
)

func (a *API) listFiles(c *gin.Context) {
	single(c, http.StatusOK, rfm.Files())
}

func (a *API) listTemplates(c *gin.Context) {
	out := []any{}
	for _, t := range rfm.Templates() {
		out = append(out, t)
	}
	if a.scp81 != nil {
		for _, t := range scp81.Templates() {
			out = append(out, t)
		}
	}
	single(c, http.StatusOK, out)
}

type templateBuildView struct {
	TemplateID string     `json:"template_id"`
	Summary    string     `json:"summary"`
	ScriptHex  string     `json:"script_hex"`
	APDUs      []rfm.APDU `json:"apdus"`
}

// buildError maps rfm.BuildScript errors: unknown template → notFound,
// unavailable or bad params → 422.
func buildError(err error, notFound int) error {
	var pe *rfm.ParamError
	switch {
	case errors.Is(err, rfm.ErrUnknownTemplate):
		return newError(notFound, "There is no template with this ID.")
	case errors.Is(err, rfm.ErrUnavailable):
		return errInvalid("This template is not available yet.")
	case errors.As(err, &pe):
		return errInvalid("%s", pe.Error())
	}
	return err
}

func (a *API) buildTemplate(c *gin.Context) {
	var req struct {
		Params map[string]any `json:"params"`
	}
	if err := bindJSON(c, &req); err != nil {
		a.fail(c, err)
		return
	}
	b, err := rfm.BuildScript(c.Param("id"), req.Params)
	if err != nil {
		a.fail(c, buildError(err, http.StatusNotFound))
		return
	}
	single(c, http.StatusOK, templateBuildView{TemplateID: b.TemplateID, Summary: b.Summary, ScriptHex: b.ScriptHex, APDUs: b.APDUs})
}
