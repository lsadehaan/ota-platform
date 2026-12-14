package controlplane

import (
	"compress/gzip"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"

	"ota-platform/internal/db"
	"ota-platform/internal/geo"
)

// Campaign globe (docs/campaign-globe.md): the same reads for real campaigns
// (/campaigns/:id/globe...) and simulations (/simulations/:id/globe...).

// SetGeo gives the API the campaign globe, which is on or off by its setting.
func (a *API) SetGeo(s *geo.Service) { a.geo = s }

// globeOn answers every globe request while the globe is off: 409 with
// campaign_globe "off", and can_turn_on when the caller may turn it on in
// the settings (admin). The globe page and widgets show that state.
func (a *API) globeOn(c *gin.Context) {
	if a.geo != nil && a.geo.Enabled() {
		return
	}
	c.Set("ota.error", "the campaign globe is off")
	c.AbortWithStatusJSON(http.StatusConflict, gin.H{
		"error":          "The campaign globe is off.",
		"campaign_globe": "off",
		"can_turn_on":    roleAllows(currentPrincipal(c).Role, permAdmin),
	})
}

func (a *API) registerGlobeRoutes(v1 *gin.RouterGroup, read, operate, admin gin.HandlerFunc) {
	v1 = v1.Group("", a.globeOn)
	v1.GET("/campaigns/:id/globe", read, a.globeSummary(false))
	v1.GET("/campaigns/:id/globe/cells", read, a.globeCells(false))
	v1.GET("/campaigns/:id/globe/issues", read, a.globeIssues(false))
	v1.GET("/campaigns/:id/globe/cells/:cell/sims", read, a.globeCellSIMs(false))

	v1.GET("/simulations", read, a.listSimulations)
	v1.POST("/simulations", operate, a.createSimulation)
	v1.GET("/simulations/:id", read, a.getSimulation)
	v1.DELETE("/simulations/:id", operate, a.deleteSimulation)
	v1.POST("/simulations/:id/pause", operate, a.pauseSimulation(true))
	v1.POST("/simulations/:id/resume", operate, a.pauseSimulation(false))
	v1.POST("/simulations/:id/issues", operate, a.addSimulationIssue)
	v1.GET("/simulations/:id/globe", read, a.globeSummary(true))
	v1.GET("/simulations/:id/globe/cells", read, a.globeCells(true))
	v1.GET("/simulations/:id/globe/issues", read, a.globeIssues(true))
	v1.GET("/simulations/:id/globe/cells/:cell/sims", read, a.globeCellSIMs(true))

	v1.GET("/locations", read, a.getLocations)
	v1.GET("/locations/switches", read, a.listLocationSwitches)
	v1.POST("/locations/switches", admin, a.importLocations(false))
	v1.POST("/locations/cells", admin, a.importLocations(true))
}

// globeCampaign is the campaign part of a globe summary.
type globeCampaign struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
}

type globeSummaryView struct {
	*geo.Summary
	Campaign   *globeCampaign  `json:"campaign,omitempty"`
	Simulation *geo.Simulation `json:"simulation,omitempty"`
}

// globeSource resolves the campaign or simulation of the request.
func (a *API) globeSource(c *gin.Context, simulated bool) (geo.Tables, string, *globeSummaryView, error) {
	id, err := pathUUID(c, "id")
	if err != nil {
		return geo.Tables{}, "", nil, err
	}
	view := &globeSummaryView{}
	if simulated {
		s, err := a.geo.Simulator().Get(c.Request.Context(), id.String())
		if errors.Is(err, geo.ErrNotFound) {
			return geo.Tables{}, "", nil, errNotFound("No simulation with id %s.", id)
		}
		if err != nil {
			return geo.Tables{}, "", nil, err
		}
		view.Simulation = s
		return geo.Simulated, id.String(), view, nil
	}
	var camp db.Campaign
	if err := a.db.WithContext(c.Request.Context()).Select("id", "name", "status").First(&camp, "id = ?", id).Error; err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return geo.Tables{}, "", nil, errNotFound("No campaign with id %s.", id)
		}
		return geo.Tables{}, "", nil, err
	}
	view.Campaign = &globeCampaign{ID: camp.ID.String(), Name: camp.Name, Status: camp.Status}
	return geo.Real, id.String(), view, nil
}

func (a *API) globeSummary(simulated bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		t, id, view, err := a.globeSource(c, simulated)
		if err != nil {
			a.fail(c, err)
			return
		}
		view.Summary, err = a.geo.Summary(c.Request.Context(), t, id)
		if err != nil {
			a.fail(c, err)
			return
		}
		single(c, http.StatusOK, view)
	}
}

func queryFloat(c *gin.Context, name string, def, lo, hi float64) (float64, error) {
	s := c.Query(name)
	if s == "" {
		return def, nil
	}
	v, err := strconv.ParseFloat(s, 64)
	if err != nil || v < lo || v > hi {
		return 0, errBadRequest("%s must be a number from %g to %g.", name, lo, hi)
	}
	return v, nil
}

func (a *API) globeCells(simulated bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		t, id, _, err := a.globeSource(c, simulated)
		if err != nil {
			a.fail(c, err)
			return
		}
		var req geo.CellsRequest
		var lvl float64
		if lvl, err = queryFloat(c, "level", 6, 0, 30); err == nil {
			req.Level = int(lvl)
			if req.Lat, err = queryFloat(c, "lat", 0, -90, 90); err == nil {
				if req.Lon, err = queryFloat(c, "lon", 0, -180, 180); err == nil {
					req.Radius, err = queryFloat(c, "radius", 90, 0.01, 180)
				}
			}
		}
		if err != nil {
			a.fail(c, err)
			return
		}
		if s := c.Query("since"); s != "" {
			if req.Since, err = strconv.ParseInt(s, 10, 64); err != nil || req.Since < 0 {
				a.fail(c, errBadRequest("since must be a change number (the cursor of an earlier answer)."))
				return
			}
		}
		if !geo.IsLevel(req.Level) {
			a.fail(c, errBadRequest("level must be one of %v.", geo.Levels))
			return
		}
		res, err := a.geo.Cells(c.Request.Context(), t, id, req)
		if err != nil {
			a.fail(c, err)
			return
		}
		writeJSONCompressed(c, gin.H{"data": res})
	}
}

// writeJSONCompressed answers with gzip when the client accepts it: a cell
// list is up to about 1.5 MB of JSON and compresses to a fifth.
func writeJSONCompressed(c *gin.Context, v any) {
	if !strings.Contains(c.GetHeader("Accept-Encoding"), "gzip") {
		c.JSON(http.StatusOK, v)
		return
	}
	c.Header("Content-Encoding", "gzip")
	c.Header("Content-Type", "application/json; charset=utf-8")
	c.Header("Vary", "Accept-Encoding")
	c.Status(http.StatusOK)
	gz, _ := gzip.NewWriterLevel(c.Writer, gzip.BestSpeed)
	_ = json.NewEncoder(gz).Encode(v)
	_ = gz.Close()
}

func (a *API) globeIssues(simulated bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		t, id, _, err := a.globeSource(c, simulated)
		if err != nil {
			a.fail(c, err)
			return
		}
		res, err := a.geo.Issues(c.Request.Context(), t, id)
		if err != nil {
			a.fail(c, err)
			return
		}
		single(c, http.StatusOK, res)
	}
}

func (a *API) globeCellSIMs(simulated bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		t, id, _, err := a.globeSource(c, simulated)
		if err != nil {
			a.fail(c, err)
			return
		}
		cell, _, ok := geo.ParseToken(c.Param("cell"))
		if !ok {
			a.fail(c, errBadRequest("cell must be the token of a map cell from the cell list."))
			return
		}
		var outcome *geo.Outcome
		if s := c.Query("outcome"); s != "" {
			o, ok := geo.ParseOutcome(s)
			if !ok {
				a.fail(c, errBadRequest("outcome must be one of %s.", strings.Join(geo.Names[:], ", ")))
				return
			}
			outcome = &o
		}
		p, err := paging(c)
		if err != nil {
			a.fail(c, err)
			return
		}
		sims, total, err := a.geo.CellSIMs(c.Request.Context(), t, id, cell, outcome, p.offset(), p.Size)
		if err != nil {
			a.fail(c, err)
			return
		}
		listResponse(c, sims, total, p)
	}
}

// ---- simulations ----

func (a *API) simulator() (*geo.Simulator, error) {
	return a.geo.Simulator(), nil
}

func (a *API) simError(err error) error {
	switch {
	case errors.Is(err, geo.ErrNotFound):
		return errNotFound("No simulation with this id.")
	case errors.Is(err, geo.ErrState):
		return errConflict("The simulation's status does not allow this.")
	}
	return err
}

func (a *API) listSimulations(c *gin.Context) {
	sim, err := a.simulator()
	if err != nil {
		a.fail(c, err)
		return
	}
	list, err := sim.List(c.Request.Context())
	if err != nil {
		a.fail(c, err)
		return
	}
	if list == nil {
		list = []*geo.Simulation{}
	}
	listResponse(c, list, int64(len(list)), pageParams{Page: 1, Size: max(len(list), 1)})
}

func (a *API) createSimulation(c *gin.Context) {
	sim, err := a.simulator()
	if err != nil {
		a.fail(c, err)
		return
	}
	var spec geo.SimSpec
	if err := bindJSON(c, &spec); err != nil {
		a.fail(c, err)
		return
	}
	if err := spec.Validate(); err != nil {
		a.fail(c, errInvalid("%s.", err.Error()))
		return
	}
	s, err := sim.Create(c.Request.Context(), spec, currentPrincipal(c).actor())
	if err != nil {
		a.fail(c, err)
		return
	}
	single(c, http.StatusCreated, s)
}

func (a *API) getSimulation(c *gin.Context) {
	sim, err := a.simulator()
	if err != nil {
		a.fail(c, err)
		return
	}
	id, err := pathUUID(c, "id")
	if err != nil {
		a.fail(c, err)
		return
	}
	s, err := sim.Get(c.Request.Context(), id.String())
	if err != nil {
		a.fail(c, a.simError(err))
		return
	}
	single(c, http.StatusOK, s)
}

func (a *API) deleteSimulation(c *gin.Context) {
	sim, err := a.simulator()
	if err != nil {
		a.fail(c, err)
		return
	}
	id, err := pathUUID(c, "id")
	if err != nil {
		a.fail(c, err)
		return
	}
	if err := sim.Delete(c.Request.Context(), id.String()); err != nil {
		a.fail(c, a.simError(err))
		return
	}
	single(c, http.StatusOK, gin.H{"id": id})
}

func (a *API) pauseSimulation(paused bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		sim, err := a.simulator()
		if err != nil {
			a.fail(c, err)
			return
		}
		id, err := pathUUID(c, "id")
		if err != nil {
			a.fail(c, err)
			return
		}
		s, err := sim.SetPaused(c.Request.Context(), id.String(), paused)
		if err != nil {
			a.fail(c, a.simError(err))
			return
		}
		single(c, http.StatusOK, s)
	}
}

func (a *API) addSimulationIssue(c *gin.Context) {
	sim, err := a.simulator()
	if err != nil {
		a.fail(c, err)
		return
	}
	id, err := pathUUID(c, "id")
	if err != nil {
		a.fail(c, err)
		return
	}
	var issue geo.IssueSpec
	if err := bindJSON(c, &issue); err != nil {
		a.fail(c, err)
		return
	}
	if err := issue.Validate(); err != nil {
		a.fail(c, errInvalid("%s.", err.Error()))
		return
	}
	s, err := sim.AddIssue(c.Request.Context(), id.String(), issue)
	if err != nil {
		a.fail(c, a.simError(err))
		return
	}
	single(c, http.StatusOK, s)
}

// ---- location tables ----

func (a *API) getLocations(c *gin.Context) {
	t, err := a.geo.Locations(c.Request.Context())
	if err != nil {
		a.fail(c, err)
		return
	}
	single(c, http.StatusOK, t)
}

func (a *API) listLocationSwitches(c *gin.Context) {
	rows, err := a.geo.SwitchRows(c.Request.Context())
	if err != nil {
		a.fail(c, err)
		return
	}
	listResponse(c, rows, int64(len(rows)), pageParams{Page: 1, Size: max(len(rows), 1)})
}

func (a *API) importLocations(cells bool) gin.HandlerFunc {
	return func(c *gin.Context) {
		file, _, err := c.Request.FormFile("file")
		if err != nil {
			a.fail(c, errBadRequest("Send the CSV as the multipart field \"file\"."))
			return
		}
		defer func() { _ = file.Close() }()
		var res *geo.ImportResult
		if cells {
			res, err = a.geo.ImportCells(c.Request.Context(), file)
		} else {
			res, err = a.geo.ImportSwitches(c.Request.Context(), file)
		}
		if errors.Is(err, geo.ErrImport) {
			c.JSON(http.StatusUnprocessableEntity, gin.H{
				"error":       "The file has errors; nothing was stored.",
				"error_count": res.ErrorCount, "details": res.Errors,
			})
			return
		}
		if err != nil {
			a.fail(c, err)
			return
		}
		single(c, http.StatusOK, res)
	}
}
