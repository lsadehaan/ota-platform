package geo

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
)

// ImportResult is the answer to a location table import. With errors nothing
// is stored.
type ImportResult struct {
	Rows       int64    `json:"rows"`
	ErrorCount int      `json:"error_count"`
	Errors     []string `json:"errors"` // at most 100
}

func (r *ImportResult) fail(line int, format string, args ...any) {
	r.ErrorCount++
	if len(r.Errors) < 100 {
		r.Errors = append(r.Errors, fmt.Sprintf("line %d: ", line)+fmt.Sprintf(format, args...))
	}
}

// ErrImport is returned (wrapped) when the file has errors; the result lists them.
var ErrImport = errors.New("the file has errors")

func headerError(err error) (*ImportResult, error) {
	return &ImportResult{ErrorCount: 1, Errors: []string{"line 1: " + err.Error()}}, ErrImport
}

// header maps column names (lower case, with aliases) to positions.
func header(rec []string, want map[string][]string, required []string) (map[string]int, error) {
	pos := map[string]int{}
	for i, h := range rec {
		h = strings.ToLower(strings.TrimSpace(strings.TrimPrefix(h, "\uFEFF")))
		for name, aliases := range want {
			for _, a := range aliases {
				if h == a {
					if _, dup := pos[name]; !dup {
						pos[name] = i
					}
				}
			}
		}
	}
	for _, r := range required {
		if _, ok := pos[r]; !ok {
			return nil, fmt.Errorf("the header has no %s column (one of %s)", r, strings.Join(want[r], ", "))
		}
	}
	return pos, nil
}

func field(rec []string, pos map[string]int, name string) string {
	i, ok := pos[name]
	if !ok || i >= len(rec) {
		return ""
	}
	return strings.TrimSpace(rec[i])
}

func parseLatLon(lat, lon string) (float64, float64, error) {
	la, err1 := strconv.ParseFloat(lat, 64)
	lo, err2 := strconv.ParseFloat(lon, 64)
	if err1 != nil || err2 != nil || la < -90 || la > 90 || lo < -180 || lo > 180 {
		return 0, 0, fmt.Errorf("lat must be -90 to 90 and lon -180 to 180 (decimal degrees)")
	}
	return la, lo, nil
}

// requeueAll puts every SIM of every campaign back in the projector's queue,
// so that new tables place them again.
const requeueAll = "INSERT INTO campaign_geo_queue (campaign_id, card_id) SELECT campaign_id, card_id FROM campaign_card_geo"

// ImportSwitches replaces the serving switch table with a CSV file with the
// columns gt_prefix, name, region, lat, lon (header required, any order).
func (s *Service) ImportSwitches(ctx context.Context, r io.Reader) (*ImportResult, error) {
	cr := csv.NewReader(r)
	cr.FieldsPerRecord = -1
	rec, err := cr.Read()
	if err != nil {
		return headerError(fmt.Errorf("the file has no CSV header: %w", err))
	}
	pos, err := header(rec, map[string][]string{
		"gt_prefix": {"gt_prefix", "gt", "msc_gt", "vlr_gt"},
		"name":      {"name", "switch", "switch_name"},
		"region":    {"region", "area"},
		"lat":       {"lat", "latitude"},
		"lon":       {"lon", "lng", "longitude"},
	}, []string{"gt_prefix", "name", "region", "lat", "lon"})
	if err != nil {
		return headerError(err)
	}
	res := &ImportResult{Errors: []string{}}
	var prefix, name, region []string
	var lats, lons []float64
	seen := map[string]int{}
	for line := 2; ; line++ {
		rec, err := cr.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			res.fail(line, "%v", err)
			break
		}
		gt := field(rec, pos, "gt_prefix")
		n, rg := field(rec, pos, "name"), field(rec, pos, "region")
		lat, lon, err := parseLatLon(field(rec, pos, "lat"), field(rec, pos, "lon"))
		switch {
		case gt == "" || len(gt) > 15 || NormalizeGT(gt) != gt:
			res.fail(line, "gt_prefix must be 1 to 15 digits, got %q", gt)
		case seen[gt] != 0:
			res.fail(line, "gt_prefix %s is also on line %d", gt, seen[gt])
		case n == "" || rg == "":
			res.fail(line, "name and region must not be empty")
		case err != nil:
			res.fail(line, "%v", err)
		default:
			seen[gt] = line
			prefix, name, region = append(prefix, gt), append(name, n), append(region, rg)
			lats, lons = append(lats, lat), append(lons, lon)
		}
	}
	res.Rows = int64(len(prefix))
	if res.ErrorCount > 0 {
		return res, ErrImport
	}
	tx, err := s.store.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx, "DELETE FROM location_switches"); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO location_switches (gt_prefix, name, region, lat, lon)
		SELECT * FROM unnest($1::text[], $2::text[], $3::text[], $4::float8[], $5::float8[])`,
		prefix, name, region, lats, lons); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, requeueAll); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return res, s.ReloadSwitches(ctx)
}

// ImportCells replaces the radio cell table with a CSV file with the columns
// mcc, mnc, area, cell, lat, lon and optionally radio and region (header
// required, any order). An OpenCellID export (radio, mcc, net, area, cell,
// unit, lon, lat, ...) is read as it is.
func (s *Service) ImportCells(ctx context.Context, r io.Reader) (*ImportResult, error) {
	cr := csv.NewReader(r)
	cr.FieldsPerRecord = -1
	cr.ReuseRecord = true
	rec, err := cr.Read()
	if err != nil {
		return headerError(fmt.Errorf("the file has no CSV header: %w", err))
	}
	pos, err := header(rec, map[string][]string{
		"mcc":    {"mcc"},
		"mnc":    {"mnc", "net"},
		"area":   {"area", "lac", "tac"},
		"cell":   {"cell", "ci", "cid", "cell_id", "eci", "nci"},
		"lat":    {"lat", "latitude"},
		"lon":    {"lon", "lng", "longitude"},
		"radio":  {"radio", "rat"},
		"region": {"region"},
	}, []string{"mcc", "mnc", "area", "cell", "lat", "lon"})
	if err != nil {
		return headerError(err)
	}
	res := &ImportResult{Errors: []string{}}

	conn, err := s.store.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer func() { _ = conn.Close() }()
	err = conn.Raw(func(driverConn any) error {
		c, ok := driverConn.(*stdlib.Conn)
		if !ok {
			return fmt.Errorf("the database driver is not pgx")
		}
		tx, err := c.Conn().Begin(ctx)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `CREATE TEMP TABLE location_cells_import
			(mcc SMALLINT, mnc SMALLINT, area INT, cell BIGINT, radio TEXT, lat FLOAT8, lon FLOAT8, region TEXT) ON COMMIT DROP`); err != nil {
			return err
		}
		line := 1
		_, err = tx.CopyFrom(ctx, pgx.Identifier{"location_cells_import"},
			[]string{"mcc", "mnc", "area", "cell", "radio", "lat", "lon", "region"},
			pgx.CopyFromFunc(func() ([]any, error) {
				for {
					rec, err := cr.Read()
					line++
					if err == io.EOF {
						return nil, nil
					}
					if err != nil {
						res.fail(line, "%v", err)
						return nil, nil
					}
					mcc, e1 := strconv.Atoi(field(rec, pos, "mcc"))
					mnc, e2 := strconv.Atoi(field(rec, pos, "mnc"))
					area, e3 := strconv.ParseInt(field(rec, pos, "area"), 10, 32)
					cell, e4 := strconv.ParseInt(field(rec, pos, "cell"), 10, 64)
					lat, lon, e5 := parseLatLon(field(rec, pos, "lat"), field(rec, pos, "lon"))
					switch {
					case e1 != nil || e2 != nil || mcc < 0 || mcc > 999 || mnc < 0 || mnc > 999:
						res.fail(line, "mcc and mnc must be numbers 0 to 999")
					case e3 != nil || e4 != nil || area < 0 || cell < 0:
						res.fail(line, "area and cell must be numbers of 0 or more")
					case e5 != nil:
						res.fail(line, "%v", e5)
					default:
						res.Rows++
						return []any{int16(mcc), int16(mnc), int32(area), cell, strings.ToUpper(field(rec, pos, "radio")),
							lat, lon, field(rec, pos, "region")}, nil
					}
				}
			}))
		if err != nil {
			return err
		}
		if res.ErrorCount > 0 {
			return ErrImport
		}
		if _, err := tx.Exec(ctx, "DELETE FROM location_cells"); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO location_cells (mcc, mnc, area, cell, radio, lat, lon, region)
			SELECT DISTINCT ON (mcc, mnc, area, cell) mcc, mnc, area, cell, radio, lat, lon, region
			FROM location_cells_import`); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, requeueAll); err != nil {
			return err
		}
		return tx.Commit(ctx)
	})
	if errors.Is(err, ErrImport) {
		return res, ErrImport
	}
	if err != nil {
		return nil, err
	}
	return res, nil
}

// LocationTables describes the two location tables.
type LocationTables struct {
	Switches           int64      `json:"switches"`
	Regions            int64      `json:"regions"`
	SwitchesImportedAt *time.Time `json:"switches_imported_at"`
	Cells              int64      `json:"cells"`
	CellsImportedAt    *time.Time `json:"cells_imported_at"`
}

// Locations returns the sizes of the location tables.
func (s *Service) Locations(ctx context.Context) (*LocationTables, error) {
	var t LocationTables
	if err := s.store.db.QueryRowContext(ctx, `SELECT count(*), count(DISTINCT region), max(imported_at) FROM location_switches`).
		Scan(&t.Switches, &t.Regions, &t.SwitchesImportedAt); err != nil {
		return nil, err
	}
	if err := s.store.db.QueryRowContext(ctx, `SELECT count(*), max(imported_at) FROM location_cells`).
		Scan(&t.Cells, &t.CellsImportedAt); err != nil {
		return nil, err
	}
	return &t, nil
}

// SwitchRows returns the serving switch table.
func (s *Service) SwitchRows(ctx context.Context) ([]Switch, error) {
	rows, err := s.store.db.QueryContext(ctx, "SELECT gt_prefix, name, region, lat, lon FROM location_switches ORDER BY gt_prefix")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []Switch{}
	for rows.Next() {
		var sw Switch
		if err := rows.Scan(&sw.GTPrefix, &sw.Name, &sw.Region, &sw.Lat, &sw.Lon); err != nil {
			return nil, err
		}
		out = append(out, sw)
	}
	return out, rows.Err()
}
