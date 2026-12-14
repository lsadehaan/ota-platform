package geo

import (
	"context"
	"database/sql"
	"fmt"
	"math"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
)

// Service is the campaign globe: the projector of real campaigns, the
// simulator and the reads behind the API. It is optional (switch.go).
type Service struct {
	store     *Store
	projector *Projector
	sim       *Simulator
	logger    *zap.Logger

	on   atomic.Bool   // the stored switch, as last read or changed
	wake chan struct{} // a change to apply now

	mu        sync.Mutex
	switches  *SwitchTable
	issues    map[string]issueCache
	firstSeen map[string]time.Time
	samples   map[string][]sample
}

type issueCache struct {
	at     time.Time
	result *IssuesResult
}

type sample struct {
	at      time.Time
	settled int64
}

// NewService creates the service on the engine's database.
func NewService(db *sql.DB, logger *zap.Logger) *Service {
	s := &Service{
		store:     NewStore(db),
		logger:    logger,
		switches:  NewSwitchTable(nil),
		issues:    map[string]issueCache{},
		firstSeen: map[string]time.Time{},
		samples:   map[string][]sample{},
		wake:      make(chan struct{}, 1),
	}
	s.projector = NewProjector(db, s.Switches, logger.Named("projector"))
	s.sim = NewSimulator(db, logger.Named("simulator"))
	return s
}

// Simulator returns the simulator.
func (s *Service) Simulator() *Simulator { return s.sim }

// Projector returns the projector of real campaigns.
func (s *Service) Projector() *Projector { return s.projector }

// Switches returns the current serving switch table.
func (s *Service) Switches() *SwitchTable {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.switches
}

// ReloadSwitches reads location_switches into memory.
func (s *Service) ReloadSwitches(ctx context.Context) error {
	rows, err := s.store.db.QueryContext(ctx, "SELECT gt_prefix, name, region, lat, lon FROM location_switches")
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	var list []Switch
	for rows.Next() {
		var sw Switch
		if err := rows.Scan(&sw.GTPrefix, &sw.Name, &sw.Region, &sw.Lat, &sw.Lon); err != nil {
			return err
		}
		list = append(list, sw)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	t := NewSwitchTable(list)
	s.mu.Lock()
	s.switches = t
	s.mu.Unlock()
	return nil
}

// switchPoll is how often the engine reads the stored switch, which follows
// a change made through another engine on the same database.
const switchPoll = 5 * time.Second

// Enabled says whether the campaign globe is on.
func (s *Service) Enabled() bool { return s.on.Load() }

// Changed applies a switch the caller has just stored, without waiting for
// the next read.
func (s *Service) Changed(on bool) {
	s.on.Store(on)
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Run follows the stored switch until ctx ends. While the globe is on it runs
// the projector and the simulator and keeps the switch table fresh (also when
// another engine imported it); while it is off none of them runs.
func (s *Service) Run(ctx context.Context) {
	running := false
	stop := func() {}
	defer func() { stop() }()
	t := time.NewTicker(switchPoll)
	defer t.Stop()
	for {
		on, err := Stored(ctx, s.store.db)
		switch {
		case err != nil:
			if ctx.Err() == nil {
				s.logger.Warn("read the campaign globe switch", zap.Error(err))
			}
		case on && !running:
			runCtx, cancel := context.WithCancel(ctx)
			stop, running = cancel, true
			go s.runOn(runCtx)
			s.logger.Info("campaign globe on")
		case !on && running:
			stop()
			stop, running = func() {}, false
			s.logger.Info("campaign globe off")
		}
		if err == nil {
			s.on.Store(on)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-s.wake:
		}
	}
}

// runOn runs the projector and the simulator until ctx ends.
func (s *Service) runOn(ctx context.Context) {
	if err := s.ReloadSwitches(ctx); err != nil && ctx.Err() == nil {
		s.logger.Warn("load serving switches", zap.Error(err))
	}
	go s.projector.Run(ctx)
	go s.sim.Run(ctx)
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if err := s.ReloadSwitches(ctx); err != nil && ctx.Err() == nil {
				s.logger.Warn("load serving switches", zap.Error(err))
			}
		}
	}
}

func cacheKey(t Tables, id string) string {
	if t.Simulated {
		return "sim/" + id
	}
	return "campaign/" + id
}

// ---- summary ----

// Summary is the campaign as a whole.
type Summary struct {
	Simulated  bool     `json:"simulated"`
	Outcomes   []string `json:"outcomes"`  // names, in the order of the count arrays
	Totals     Counts   `json:"totals"`    // every SIM
	Unlocated  Counts   `json:"unlocated"` // SIMs without a position (not on the map)
	SIMs       int64    `json:"sims"`
	Settled    int64    `json:"settled"`
	RatePerSec float64  `json:"rate_per_sec"` // SIMs settled per second over the last minute
	ETASeconds *float64 `json:"eta_seconds"`  // until every SIM is settled at that rate
	Cursor     int64    `json:"cursor"`       // newest change number
	Levels     []int    `json:"levels"`
	MaxCells   int      `json:"max_cells"`
}

// Summary returns the totals of a campaign.
func (s *Service) Summary(ctx context.Context, t Tables, id string) (*Summary, error) {
	located, unlocated, seq, err := s.store.Totals(ctx, t, id)
	if err != nil {
		return nil, err
	}
	total := located
	total.Add(unlocated)
	sum := &Summary{
		Simulated: t.Simulated, Outcomes: Names[:], Totals: total, Unlocated: unlocated,
		SIMs: total.Total(), Settled: total.Settled() + total[Skipped], Cursor: seq, Levels: Levels, MaxCells: MaxCells,
	}
	sum.RatePerSec = s.rate(cacheKey(t, id), sum.Settled)
	if left := total[NotStarted] + total[Waiting]; sum.RatePerSec > 0 && left > 0 {
		eta := float64(left) / sum.RatePerSec
		sum.ETASeconds = &eta
	}
	return sum, nil
}

// rate keeps a minute of samples per campaign and returns SIMs per second.
func (s *Service) rate(key string, settled int64) float64 {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	list := append(s.samples[key], sample{now, settled})
	for len(list) > 1 && now.Sub(list[0].at) > 70*time.Second {
		list = list[1:]
	}
	if len(list) > 600 {
		list = list[len(list)-600:]
	}
	s.samples[key] = list
	first := list[0]
	if dt := now.Sub(first.at).Seconds(); dt >= 3 {
		return math.Max(0, float64(settled-first.settled)/dt)
	}
	return 0
}

// ---- cells ----

// CellView is a cell for the map: token, centre and counts.
type CellView struct {
	Cell   int64
	Counts Counts
}

// CellList encodes as [[token, lat, lon, n0, ..., n7], ...], the compact form
// of up to MaxCells cells.
type CellList []CellView

// MarshalJSON writes the compact form.
func (l CellList) MarshalJSON() ([]byte, error) {
	b := make([]byte, 0, 64*len(l)+2)
	b = append(b, '[')
	for i, c := range l {
		if i > 0 {
			b = append(b, ',')
		}
		lat, lon := Center(c.Cell)
		b = append(b, '[', '"')
		b = append(b, Token(c.Cell)...)
		b = append(b, '"', ',')
		b = strconv.AppendFloat(b, math.Round(lat*1e4)/1e4, 'f', -1, 64)
		b = append(b, ',')
		b = strconv.AppendFloat(b, math.Round(lon*1e4)/1e4, 'f', -1, 64)
		for _, n := range c.Counts {
			b = append(b, ',')
			b = strconv.AppendInt(b, n, 10)
		}
		b = append(b, ']')
	}
	return append(b, ']'), nil
}

// CellsRequest asks for the cells of a view.
type CellsRequest struct {
	Level    int     // wanted level; a coarser one is used when it would give more than MaxCells
	Lat, Lon float64 // view centre
	Radius   float64 // view radius in degrees; 90 or more: the whole globe
	Since    int64   // only cells changed after this change number (0: all)
}

// CellsResult is the answer.
type CellsResult struct {
	Simulated bool     `json:"simulated"`
	Level     int      `json:"level"`
	Since     int64    `json:"since"`
	Cursor    int64    `json:"cursor"` // ask again with since=cursor for the changes
	Cells     CellList `json:"cells"`
	QueryMS   float64  `json:"query_ms"`
}

// Cells returns the cells in a view.
func (s *Service) Cells(ctx context.Context, t Tables, id string, req CellsRequest) (*CellsResult, error) {
	start := time.Now()
	level := req.Level
	if !IsLevel(level) {
		level = 6
	}
	ranges := ViewRanges(req.Lat, req.Lon, req.Radius)
	if req.Since == 0 {
		for level > Levels[0] {
			n, err := s.store.CountCells(ctx, t, id, level, ranges)
			if err != nil {
				return nil, err
			}
			if n <= MaxCells {
				break
			}
			level -= 2
		}
	}
	_, _, seq, err := s.store.Totals(ctx, t, id)
	if err != nil {
		return nil, err
	}
	cells, maxSeq, err := s.store.Cells(ctx, t, id, level, ranges, req.Since, MaxCells)
	if err != nil {
		return nil, err
	}
	res := &CellsResult{Simulated: t.Simulated, Level: level, Since: req.Since, Cursor: max(seq, maxSeq, req.Since)}
	res.Cells = make(CellList, len(cells))
	for i, c := range cells {
		res.Cells[i] = CellView{Cell: c.Cell, Counts: c.Counts}
	}
	res.QueryMS = float64(time.Since(start).Microseconds()) / 1000
	return res, nil
}

// ---- issues ----

// Issue is a local issue: an area or a serving switch region where one kind
// of failure is much more frequent than in the rest of the campaign.
type Issue struct {
	ID        string    `json:"id"`
	Kind      string    `json:"kind"` // area or region
	Outcome   string    `json:"outcome"`
	Label     string    `json:"label"`
	Region    string    `json:"region"`
	Lat       float64   `json:"lat"`
	Lon       float64   `json:"lon"`
	RadiusKm  float64   `json:"radius_km"`
	Cells     []string  `json:"cells"` // area: the cells that make it up
	SIMs      int64     `json:"sims"`  // SIMs with a final result
	Failures  int64     `json:"failures"`
	Rate      float64   `json:"rate"`
	Baseline  float64   `json:"baseline"` // the rate in the rest of the campaign
	Ratio     float64   `json:"ratio"`
	P         float64   `json:"p"`
	FirstSeen time.Time `json:"first_seen"`
	Shared    []Shared  `json:"shared"`
}

// IssuesResult is the answer of the search.
type IssuesResult struct {
	Simulated  bool               `json:"simulated"`
	Settled    int64              `json:"settled"`
	Baseline   map[string]float64 `json:"baseline"` // campaign-wide rate per failure kind
	Thresholds DetectConfig       `json:"thresholds"`
	Issues     []Issue            `json:"issues"`
	QueryMS    float64            `json:"query_ms"`
}

// MaxIssues is the most issues listed.
const MaxIssues = 20

// Issues finds the local issues of a campaign (cached for 5 seconds).
func (s *Service) Issues(ctx context.Context, t Tables, id string) (*IssuesResult, error) {
	key := cacheKey(t, id)
	s.mu.Lock()
	if c, ok := s.issues[key]; ok && time.Since(c.at) < 5*time.Second {
		s.mu.Unlock()
		return c.result, nil
	}
	s.mu.Unlock()

	start := time.Now()
	cfg := DefaultDetect
	located, unlocated, _, err := s.store.Totals(ctx, t, id)
	if err != nil {
		return nil, err
	}
	total := located
	total.Add(unlocated)
	res := &IssuesResult{Simulated: t.Simulated, Settled: total.Settled(), Baseline: map[string]float64{}, Thresholds: cfg, Issues: []Issue{}}
	for _, o := range Failures {
		if n := total.Settled(); n > 0 {
			res.Baseline[o.String()] = float64(total[o]) / float64(n)
		}
	}

	// Areas are tested against the located SIMs only, so that a campaign with
	// many SIMs without a position does not shift the comparison.
	cells, err := s.store.IssueCells(ctx, t, id, cfg.MinSettled)
	if err != nil {
		return nil, err
	}
	areas := FindAreas(cells, located, cfg)
	regions, err := s.store.Regions(ctx, t, id)
	if err != nil {
		return nil, err
	}
	var regionTotal Counts
	for _, r := range regions {
		regionTotal.Add(r.Counts)
	}
	flags := FindRegions(regions, regionTotal, cfg)

	now := time.Now().UTC()
	covered := map[string]bool{}
	for _, a := range areas {
		if len(res.Issues) >= MaxIssues {
			break
		}
		is := Issue{
			ID: fmt.Sprintf("area-%s-%s", a.Outcome, Token(Parent(a.PeakCell, 6))), Kind: "area", Outcome: a.Outcome.String(),
			Lat: round4(a.Lat), Lon: round4(a.Lon), RadiusKm: math.Round(a.RadiusKm*10) / 10,
			SIMs: a.Settled, Failures: a.Failures, Rate: a.Rate, Baseline: a.Baseline, Ratio: a.Ratio, P: a.P,
		}
		for _, c := range a.Cells {
			is.Cells = append(is.Cells, Token(c))
		}
		if len(res.Issues) < 10 {
			is.Shared, err = s.store.SharedAttributes(ctx, t, id, a.Outcome, a.Cells, "")
			if err != nil {
				return nil, err
			}
		}
		for _, sh := range is.Shared {
			if sh.Attribute == "region" && sh.Share >= 0.5 {
				is.Region = sh.Value
				covered[a.Outcome.String()+"/"+sh.Value] = true
			}
		}
		is.Label = is.Region
		if is.Label == "" {
			is.Label = fmt.Sprintf("Area at %.1f, %.1f", is.Lat, is.Lon)
		}
		res.Issues = append(res.Issues, is)
	}
	for _, f := range flags {
		if len(res.Issues) >= MaxIssues {
			break
		}
		if covered[f.Outcome.String()+"/"+f.Region] {
			continue
		}
		is := Issue{
			ID: "region-" + f.Outcome.String() + "-" + f.Region, Kind: "region", Outcome: f.Outcome.String(),
			Label: f.Region, Region: f.Region, Cells: []string{},
			SIMs: f.Settled, Failures: f.Failures, Rate: f.Rate, Baseline: f.Baseline, Ratio: f.Ratio, P: f.P,
		}
		if f.HasPos {
			is.Lat, is.Lon = round4(f.Lat), round4(f.Lon)
		}
		if len(res.Issues) < 10 {
			is.Shared, err = s.store.SharedAttributes(ctx, t, id, f.Outcome, nil, f.Region)
			if err != nil {
				return nil, err
			}
		}
		res.Issues = append(res.Issues, is)
	}

	s.mu.Lock()
	for i := range res.Issues {
		k := key + "/" + res.Issues[i].ID
		first, ok := s.firstSeen[k]
		if !ok {
			first = now
			s.firstSeen[k] = now
		}
		res.Issues[i].FirstSeen = first
		if res.Issues[i].Shared == nil {
			res.Issues[i].Shared = []Shared{}
		}
	}
	res.QueryMS = float64(time.Since(start).Microseconds()) / 1000
	s.issues[key] = issueCache{at: time.Now(), result: res}
	s.mu.Unlock()
	return res, nil
}

func round4(v float64) float64 { return math.Round(v*1e4) / 1e4 }

// ---- SIMs of a cell ----

// CellSIM is one SIM in a cell's list.
type CellSIM struct {
	ID        string  `json:"id"` // card id, or "SIM <n>" in a simulation
	ICCID     string  `json:"iccid"`
	MSISDN    string  `json:"msisdn"`
	Outcome   string  `json:"outcome"`
	LocatedBy string  `json:"located_by"` // radio_cell, switch
	Lat       float64 `json:"lat"`
	Lon       float64 `json:"lon"`
	Region    string  `json:"region"`
	Switch    string  `json:"switch"`
	RadioCell string  `json:"radio_cell"`
	CardType  string  `json:"card_type"`
}

// CellSIMs lists the SIMs inside cell, optionally only those with outcome.
func (s *Service) CellSIMs(ctx context.Context, t Tables, id string, cell int64, outcome *Outcome, offset, limit int) ([]CellSIM, int64, error) {
	r := CellRange(cell)
	where := "g.campaign_id = $1 AND g.cell BETWEEN $2 AND $3"
	args := []any{id, r.Min, r.Max}
	if outcome != nil {
		args = append(args, int16(*outcome))
		where += " AND g.outcome = $4"
	}
	var total int64
	if err := s.store.db.QueryRowContext(ctx, fmt.Sprintf("SELECT count(*) FROM %s g WHERE %s", t.SIMs, where), args...).Scan(&total); err != nil {
		return nil, 0, err
	}
	var q string
	if t.Simulated {
		q = fmt.Sprintf(`SELECT 'SIM ' || g.sim_no, '', '', g.outcome, g.located_by, g.cell, g.region, g.switch_gt, g.radio_cell, g.card_type
			FROM %s g WHERE %s ORDER BY g.sim_no LIMIT %d OFFSET %d`, t.SIMs, where, limit, offset)
	} else {
		q = fmt.Sprintf(`SELECT g.card_id::text, COALESCE(c.iccid, ''), COALESCE(c.msisdn, ''), g.outcome, g.located_by, g.cell,
				g.region, g.switch_gt, g.radio_cell, g.card_type
			FROM %s g LEFT JOIN cards c ON c.id = g.card_id WHERE %s ORDER BY c.iccid LIMIT %d OFFSET %d`, t.SIMs, where, limit, offset)
	}
	rows, err := s.store.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()
	sw := s.Switches()
	out := []CellSIM{}
	for rows.Next() {
		var c CellSIM
		var o Outcome
		var lb Located
		var leaf int64
		if err := rows.Scan(&c.ID, &c.ICCID, &c.MSISDN, &o, &lb, &leaf, &c.Region, &c.Switch, &c.RadioCell, &c.CardType); err != nil {
			return nil, 0, err
		}
		c.Outcome = o.String()
		c.LocatedBy = map[Located]string{LocatedCell: "radio_cell", LocatedSwitch: "switch"}[lb]
		c.Lat, c.Lon = Center(leaf)
		c.Lat, c.Lon = round4(c.Lat), round4(c.Lon)
		if !t.Simulated && c.Switch != "" {
			if found, ok := sw.Lookup(c.Switch); ok {
				c.Switch = found.Name + " (" + c.Switch + ")"
			}
		}
		out = append(out, c)
	}
	return out, total, rows.Err()
}
