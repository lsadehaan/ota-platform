package geo

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	"go.uber.org/zap"
)

// The simulator runs synthetic campaigns for demonstrations and load tests:
// synthetic SIMs around world population centres, sent at a fixed rate, with
// outcomes drawn at random and local issues that can be injected. It writes
// only the simulation_* tables, never cards, campaigns or campaign_*.

// MaxSimSIMs and MaxSimRate bound a simulation.
const (
	MaxSimSIMs = 10_000_000
	MaxSimRate = 100_000
)

// simWait is how long a simulated SIM waits between send and outcome.
const simWait = 25 * time.Second

// simLock keeps a second engine from advancing the same simulations.
const simLock = 74_210

// IssueSpec is a local issue injected into a simulation: from AddedAt on, a
// share Rate of the SIMs within RadiusKm of the position (and of CardType, if
// given) ends with Outcome.
type IssueSpec struct {
	Lat      float64   `json:"lat"`
	Lon      float64   `json:"lon"`
	RadiusKm float64   `json:"radius_km"`
	Outcome  string    `json:"outcome"`
	Rate     float64   `json:"rate"`
	CardType string    `json:"card_type,omitempty"`
	AddedAt  time.Time `json:"added_at"`
}

// Validate checks an issue.
func (i *IssueSpec) Validate() error {
	o, ok := ParseOutcome(i.Outcome)
	switch {
	case !ok || !o.IsFailure():
		return fmt.Errorf("outcome must be one of not_delivered, refused, no_reply, other_failed")
	case i.Lat < -90 || i.Lat > 90 || i.Lon < -180 || i.Lon > 180:
		return fmt.Errorf("lat must be -90 to 90 and lon -180 to 180")
	case i.RadiusKm <= 0 || i.RadiusKm > 2000:
		return fmt.Errorf("radius_km must be above 0 and at most 2000")
	case i.Rate <= 0 || i.Rate > 1:
		return fmt.Errorf("rate must be above 0 and at most 1")
	}
	return nil
}

// SimSpec is the request for a new simulation.
type SimSpec struct {
	Name         string      `json:"name"`
	SIMs         int64       `json:"sims"`
	RatePerSec   int         `json:"rate_per_sec"`
	StartPercent float64     `json:"start_percent"` // share already sent when it starts (0-100)
	Issues       []IssueSpec `json:"issues"`
}

// Validate checks the spec and fills in the defaults.
func (s *SimSpec) Validate() error {
	if s.Name == "" {
		s.Name = "Simulated campaign"
	}
	if s.SIMs <= 0 || s.SIMs > MaxSimSIMs {
		return fmt.Errorf("sims must be 1 to %d", MaxSimSIMs)
	}
	if s.RatePerSec == 0 {
		s.RatePerSec = 400
	}
	if s.RatePerSec < 1 || s.RatePerSec > MaxSimRate {
		return fmt.Errorf("rate_per_sec must be 1 to %d", MaxSimRate)
	}
	if s.StartPercent < 0 || s.StartPercent > 100 {
		return fmt.Errorf("start_percent must be 0 to 100")
	}
	for i := range s.Issues {
		if err := s.Issues[i].Validate(); err != nil {
			return fmt.Errorf("issue %d: %w", i+1, err)
		}
	}
	return nil
}

// Simulation is a simulated campaign.
type Simulation struct {
	ID          string      `json:"id"`
	Name        string      `json:"name"`
	Simulated   bool        `json:"simulated"` // always true
	Status      string      `json:"status"`    // generating, running, paused, completed, failed
	SIMs        int64       `json:"sims"`
	RatePerSec  int         `json:"rate_per_sec"`
	Sent        int64       `json:"sent"`
	Settled     int64       `json:"settled"`
	Issues      []IssueSpec `json:"issues"`
	Error       string      `json:"error"`
	CreatedBy   string      `json:"created_by"`
	CreatedAt   time.Time   `json:"created_at"`
	StartedAt   *time.Time  `json:"started_at"`
	CompletedAt *time.Time  `json:"completed_at"`
	seed        int64
}

// ErrNotFound is returned for an unknown simulation.
var ErrNotFound = errors.New("not found")

// ErrState is returned for an action the simulation's status does not allow.
var ErrState = errors.New("not allowed in this status")

// Simulator creates and advances simulations.
type Simulator struct {
	db     *sql.DB
	logger *zap.Logger

	mu         sync.Mutex
	generating map[string]context.CancelFunc
	carry      map[string]float64
	lastTick   map[string]time.Time
	runCtx     context.Context
}

// NewSimulator creates the simulator.
func NewSimulator(db *sql.DB, logger *zap.Logger) *Simulator {
	return &Simulator{db: db, logger: logger, generating: map[string]context.CancelFunc{},
		carry: map[string]float64{}, lastTick: map[string]time.Time{}, runCtx: context.Background()}
}

const simCols = `id::text, name, status, sims, rate_per_sec, sent, settled, issues, error, COALESCE(created_by, ''),
	created_at, started_at, completed_at, seed`

func scanSim(row interface{ Scan(...any) error }) (*Simulation, error) {
	s := &Simulation{Simulated: true}
	var issues []byte
	var started, completed sql.NullTime
	if err := row.Scan(&s.ID, &s.Name, &s.Status, &s.SIMs, &s.RatePerSec, &s.Sent, &s.Settled, &issues, &s.Error,
		&s.CreatedBy, &s.CreatedAt, &started, &completed, &s.seed); err != nil {
		return nil, err
	}
	if err := json.Unmarshal(issues, &s.Issues); err != nil {
		return nil, err
	}
	if s.Issues == nil {
		s.Issues = []IssueSpec{}
	}
	if started.Valid {
		t := started.Time.UTC()
		s.StartedAt = &t
	}
	if completed.Valid {
		t := completed.Time.UTC()
		s.CompletedAt = &t
	}
	s.CreatedAt = s.CreatedAt.UTC()
	return s, nil
}

// List returns every simulation, newest first.
func (m *Simulator) List(ctx context.Context) ([]*Simulation, error) {
	rows, err := m.db.QueryContext(ctx, "SELECT "+simCols+" FROM simulations ORDER BY created_at DESC")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*Simulation
	for rows.Next() {
		s, err := scanSim(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// Get returns one simulation.
func (m *Simulator) Get(ctx context.Context, id string) (*Simulation, error) {
	s, err := scanSim(m.db.QueryRowContext(ctx, "SELECT "+simCols+" FROM simulations WHERE id = $1", id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return s, err
}

// Create stores a simulation and generates its SIMs in the background
// (status generating, then running).
func (m *Simulator) Create(ctx context.Context, spec SimSpec, createdBy string) (*Simulation, error) {
	now := time.Now().UTC()
	for i := range spec.Issues {
		spec.Issues[i].AddedAt = now
	}
	if spec.Issues == nil {
		spec.Issues = []IssueSpec{}
	}
	issues, _ := json.Marshal(spec.Issues)
	seed := now.UnixNano() & math.MaxInt32
	var id string
	err := m.db.QueryRowContext(ctx, `INSERT INTO simulations (name, sims, rate_per_sec, seed, issues, created_by)
		VALUES ($1, $2, $3, $4, $5, $6) RETURNING id::text`,
		spec.Name, spec.SIMs, spec.RatePerSec, seed, string(issues), createdBy).Scan(&id)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	gctx, cancel := context.WithCancel(m.runCtx)
	m.generating[id] = cancel
	m.mu.Unlock()
	go func() {
		defer cancel()
		start := time.Now()
		err := m.generate(gctx, id, spec, seed)
		m.mu.Lock()
		delete(m.generating, id)
		m.mu.Unlock()
		if err != nil {
			m.logger.Warn("simulation generation failed", zap.String("simulation_id", id), zap.Error(err))
			_, _ = m.db.ExecContext(context.Background(),
				"UPDATE simulations SET status = 'failed', error = $2 WHERE id = $1 AND status = 'generating'", id, err.Error())
			return
		}
		m.logger.Info("simulation generated", zap.String("simulation_id", id), zap.Int64("sims", spec.SIMs),
			zap.Duration("took", time.Since(start)))
	}()
	return m.Get(ctx, id)
}

// Delete removes a simulation and its SIMs.
func (m *Simulator) Delete(ctx context.Context, id string) error {
	m.mu.Lock()
	if cancel := m.generating[id]; cancel != nil {
		cancel()
	}
	m.mu.Unlock()
	res, err := m.db.ExecContext(ctx, "DELETE FROM simulations WHERE id = $1", id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	return nil
}

// SetPaused pauses a running simulation or resumes a paused one.
func (m *Simulator) SetPaused(ctx context.Context, id string, paused bool) (*Simulation, error) {
	from, to := "running", "paused"
	if !paused {
		from, to = "paused", "running"
	}
	res, err := m.db.ExecContext(ctx, "UPDATE simulations SET status = $3 WHERE id = $1 AND status = $2", id, from, to)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if _, err := m.Get(ctx, id); err != nil {
			return nil, err
		}
		return nil, ErrState
	}
	m.mu.Lock()
	delete(m.lastTick, id)
	m.mu.Unlock()
	return m.Get(ctx, id)
}

// AddIssue injects a local issue into a simulation that has not finished.
func (m *Simulator) AddIssue(ctx context.Context, id string, issue IssueSpec) (*Simulation, error) {
	issue.AddedAt = time.Now().UTC()
	b, _ := json.Marshal([]IssueSpec{issue})
	res, err := m.db.ExecContext(ctx, `UPDATE simulations SET issues = issues || $2::jsonb
		WHERE id = $1 AND status IN ('generating', 'running', 'paused')`, id, string(b))
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		if _, err := m.Get(ctx, id); err != nil {
			return nil, err
		}
		return nil, ErrState
	}
	return m.Get(ctx, id)
}

// ---- the synthetic SIMs ----

// splitmix64 is the random number generator: SIM n of a simulation always gets
// the same numbers.
type splitmix uint64

func (s *splitmix) next() uint64 {
	*s += 0x9E3779B97F4A7C15
	z := uint64(*s)
	z = (z ^ (z >> 30)) * 0xBF58476D1CE4E5B9
	z = (z ^ (z >> 27)) * 0x94D049BB133111EB
	return z ^ (z >> 31)
}

func (s *splitmix) float() float64 { return float64(s.next()>>11) / (1 << 53) }

func (s *splitmix) normal() float64 {
	u1, u2 := s.float(), s.float()
	if u1 < 1e-12 {
		u1 = 1e-12
	}
	return math.Sqrt(-2*math.Log(u1)) * math.Cos(2*math.Pi*u2)
}

// simModel draws the synthetic SIMs of a simulation.
type simModel struct {
	seed      uint64
	cum       []float64
	regionMul []float64 // per place: how much more often its SIMs are not delivered
}

func newSimModel(seed int64) *simModel {
	m := &simModel{seed: uint64(seed)}
	total := 0.0
	r := splitmix(uint64(seed) ^ 0x5EED)
	for _, p := range places {
		total += p.weight
		m.cum = append(m.cum, total)
		m.regionMul = append(m.regionMul, 0.6+0.9*r.float())
	}
	for i := range m.cum {
		m.cum[i] /= total
	}
	return m
}

// cardTypes are the synthetic card batches and their shares.
var cardTypes = []struct {
	name  string
	share float64
}{{"Batch A", 0.30}, {"Batch B", 0.25}, {"Batch C", 0.20}, {"Batch D", 0.15}, {"Batch E", 0.10}}

type simSIM struct {
	cell                          int64
	place                         int
	region, switchGT, radio, card string
}

// sim returns SIM n (1-based).
func (m *simModel) sim(n int64) simSIM {
	r := splitmix(m.seed ^ uint64(n)*0x2545F4914F6CDD1D)
	pi := sort.SearchFloat64s(m.cum, r.float())
	if pi >= len(places) {
		pi = len(places) - 1
	}
	p := places[pi]
	sigma := 6 + 3*math.Sqrt(p.weight) // km
	if r.float() < 0.15 {
		sigma = 60 // the country around the town
	}
	dy, dx := r.normal()*sigma, r.normal()*sigma
	lat := math.Max(-85, math.Min(85, p.lat+dy/111.2))
	lon := p.lon + dx/(111.2*math.Cos(lat*math.Pi/180))
	if lon > 180 {
		lon -= 360
	} else if lon < -180 {
		lon += 360
	}
	switches := 1 + int(p.weight/4)
	if switches > 8 {
		switches = 8
	}
	sw := int(r.float() * float64(switches))
	u := r.float()
	card := cardTypes[len(cardTypes)-1].name
	for _, ct := range cardTypes {
		if u < ct.share {
			card = ct.name
			break
		}
		u -= ct.share
	}
	cell := LeafCell(lat, lon)
	// Radio cell: one per level-13 grid cell (about 1 km), in test network 001-01.
	radio := uint64(Parent(cell, 13)) >> 34 & 0xFFFFFFF
	return simSIM{
		cell:     cell,
		place:    pi,
		region:   fmt.Sprintf("Region %d", pi+1),
		switchGT: fmt.Sprintf("1999%03d%02d", pi+1, sw+1),
		radio:    fmt.Sprintf("1-1-%d-%d", (pi+1)*16+sw, radio),
		card:     card,
	}
}

// outcome draws the final outcome of SIM n, decided at time at.
func (m *simModel) outcome(n int64, s simSIM, issues []IssueSpec, at time.Time) Outcome {
	r := splitmix(m.seed ^ uint64(n)*0x9E3779B97F4A7C15 ^ 0xC0FFEE)
	u := r.float()
	if len(issues) > 0 {
		lat, lon := Center(s.cell)
		for _, is := range issues {
			if is.AddedAt.After(at) || (is.CardType != "" && is.CardType != s.card) {
				continue
			}
			if distanceKm(lat, lon, is.Lat, is.Lon) > is.RadiusKm {
				continue
			}
			if r.float() < is.Rate {
				o, _ := ParseOutcome(is.Outcome)
				return o
			}
		}
	}
	notDelivered := 0.03 * m.regionMul[s.place]
	switch {
	case u < notDelivered:
		return NotDelivered
	case u < notDelivered+0.012:
		return NoReply
	case u < notDelivered+0.016:
		return Refused
	case u < notDelivered+0.019:
		return OtherFailed
	}
	return Done
}

// generate writes the SIMs and their totals, then starts the simulation.
func (m *Simulator) generate(ctx context.Context, id string, spec SimSpec, seed int64) error {
	model := newSimModel(seed)
	n := spec.SIMs
	sent := int64(math.Round(float64(n) * spec.StartPercent / 100))
	settled := sent - int64(float64(spec.RatePerSec)*simWait.Seconds())
	if sent == n {
		settled = n
	}
	if settled < 0 {
		settled = 0
	}
	now := time.Now().UTC()
	deltas := NewDeltas()

	conn, err := m.db.Conn(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = conn.Close() }()
	var i int64
	err = conn.Raw(func(driverConn any) error {
		c, ok := driverConn.(*stdlib.Conn)
		if !ok {
			return fmt.Errorf("the database driver is not pgx")
		}
		_, err := c.Conn().CopyFrom(ctx, pgx.Identifier{"simulation_sims"},
			[]string{"campaign_id", "sim_no", "outcome", "located_by", "cell", "region", "switch_gt", "radio_cell", "card_type"},
			pgx.CopyFromFunc(func() ([]any, error) {
				if i >= n {
					return nil, nil
				}
				i++
				s := model.sim(i)
				o := NotStarted
				switch {
				case i <= settled:
					o = model.outcome(i, s, spec.Issues, now)
				case i <= sent:
					o = Waiting
				}
				deltas.Add(s.cell, s.region, o, +1)
				return []any{id, int32(i), int16(o), int16(LocatedCell), s.cell, s.region, s.switchGT, s.radio, s.card}, nil
			}))
		return err
	})
	if err != nil {
		return fmt.Errorf("write SIMs: %w", err)
	}
	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := deltas.Apply(ctx, tx, Simulated, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE simulations SET status = 'running', sent = $2, settled = $3, started_at = now()
		WHERE id = $1 AND status = 'generating'`, id, sent, settled); err != nil {
		return err
	}
	return tx.Commit()
}

// Run advances the running simulations once a second until ctx ends.
func (m *Simulator) Run(ctx context.Context) {
	m.mu.Lock()
	m.runCtx = ctx
	m.mu.Unlock()
	// A generation the engine did not finish cannot be resumed.
	if _, err := m.db.ExecContext(ctx, `UPDATE simulations SET status = 'failed',
		error = 'the engine stopped while the SIMs were being generated' WHERE status = 'generating'`); err != nil && ctx.Err() == nil {
		m.logger.Warn("simulations: mark unfinished generations", zap.Error(err))
	}
	t := time.NewTicker(time.Second)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		sims, err := m.running(ctx)
		if err != nil {
			if ctx.Err() == nil {
				m.logger.Warn("simulations: list running", zap.Error(err))
			}
			continue
		}
		for _, s := range sims {
			if err := m.tick(ctx, s); err != nil && ctx.Err() == nil {
				m.logger.Warn("simulation step failed", zap.String("simulation_id", s.ID), zap.Error(err))
			}
		}
	}
}

func (m *Simulator) running(ctx context.Context) ([]*Simulation, error) {
	rows, err := m.db.QueryContext(ctx, "SELECT "+simCols+" FROM simulations WHERE status = 'running'")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []*Simulation
	for rows.Next() {
		s, err := scanSim(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// tick advances one simulation by the time since its last step.
func (m *Simulator) tick(ctx context.Context, s *Simulation) error {
	now := time.Now()
	m.mu.Lock()
	last, ok := m.lastTick[s.ID]
	m.lastTick[s.ID] = now
	dt := now.Sub(last).Seconds()
	if !ok || dt > 5 {
		dt = 1
	}
	k := float64(s.RatePerSec)*dt + m.carry[s.ID]
	step := int64(k)
	m.carry[s.ID] = k - float64(step)
	m.mu.Unlock()

	sent := min(s.SIMs, s.Sent+step)
	settled := s.Settled
	target := sent - int64(float64(s.RatePerSec)*simWait.Seconds())
	if s.Sent == s.SIMs {
		target = s.Settled + step // nothing left to send: the waiting ones finish
	}
	if target > settled {
		settled = min(sent, target)
	}
	if sent == s.Sent && settled == s.Settled {
		return nil
	}

	tx, err := m.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	var locked bool
	if err := tx.QueryRowContext(ctx, "SELECT pg_try_advisory_xact_lock($1)", simLock).Scan(&locked); err != nil || !locked {
		return err
	}
	deltas := NewDeltas()
	if sent > s.Sent {
		rows, err := tx.QueryContext(ctx, `UPDATE simulation_sims SET outcome = 1
			WHERE campaign_id = $1 AND sim_no > $2 AND sim_no <= $3 AND outcome = 0
			RETURNING COALESCE(cell, 0), region`, s.ID, s.Sent, sent)
		if err != nil {
			return fmt.Errorf("send: %w", err)
		}
		for rows.Next() {
			var cell int64
			var region string
			if err := rows.Scan(&cell, &region); err != nil {
				_ = rows.Close()
				return err
			}
			deltas.Move(cell, region, NotStarted, cell, region, Waiting)
		}
		_ = rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
	}
	if settled > s.Settled {
		model := newSimModel(s.seed)
		rows, err := tx.QueryContext(ctx, `SELECT sim_no, COALESCE(cell, 0), region, card_type FROM simulation_sims
			WHERE campaign_id = $1 AND sim_no > $2 AND sim_no <= $3 AND outcome = 1`, s.ID, s.Settled, settled)
		if err != nil {
			return fmt.Errorf("settle: %w", err)
		}
		var nos []int32
		var outs []int16
		at := now.UTC() // an issue counts for the outcomes drawn after it was added
		for rows.Next() {
			var no int32
			var sim simSIM
			if err := rows.Scan(&no, &sim.cell, &sim.region, &sim.card); err != nil {
				_ = rows.Close()
				return err
			}
			sim.place = model.sim(int64(no)).place
			o := model.outcome(int64(no), sim, s.Issues, at)
			nos, outs = append(nos, no), append(outs, int16(o))
			deltas.Move(sim.cell, sim.region, Waiting, sim.cell, sim.region, o)
		}
		_ = rows.Close()
		if err := rows.Err(); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE simulation_sims s SET outcome = u.o
			FROM unnest($2::int[], $3::smallint[]) AS u(no, o)
			WHERE s.campaign_id = $1 AND s.sim_no = u.no`, s.ID, nos, outs); err != nil {
			return fmt.Errorf("store outcomes: %w", err)
		}
	}
	if _, err := tx.ExecContext(ctx, `UPDATE simulations SET sent = $2, settled = $3,
			status = CASE WHEN $3 >= sims THEN 'completed' ELSE status END,
			completed_at = CASE WHEN $3 >= sims THEN now() ELSE completed_at END
		WHERE id = $1`, s.ID, sent, settled); err != nil {
		return err
	}
	if _, err := deltas.Apply(ctx, tx, Simulated, s.ID); err != nil {
		return err
	}
	return tx.Commit()
}
