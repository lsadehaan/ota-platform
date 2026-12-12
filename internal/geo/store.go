package geo

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
)

// Tables names the tables of one kind of campaign: real campaigns or
// simulations. The two never share a table.
type Tables struct {
	Simulated bool
	SIMs      string // one row per SIM
	Key       string // the SIM column of SIMs
	Cells     string // running totals per level and cell
	Regions   string // running totals per serving switch region
	Totals    string // running totals per campaign, located or not
}

// Real are the tables of real campaigns.
var Real = Tables{
	SIMs: "campaign_card_geo", Key: "card_id",
	Cells: "campaign_geo_cells", Regions: "campaign_geo_regions", Totals: "campaign_geo_totals",
}

// Simulated are the simulator's tables.
var Simulated = Tables{
	Simulated: true,
	SIMs:      "simulation_sims", Key: "sim_no",
	Cells: "simulation_geo_cells", Regions: "simulation_geo_regions", Totals: "simulation_geo_totals",
}

// countCols are the count columns in Outcome order.
const countCols = "n_not_started, n_waiting, n_done, n_not_delivered, n_refused, n_no_reply, n_other_failed, n_skipped"

// settledExpr is the number of SIMs with a final result in a row.
const settledExpr = "(n_done + n_not_delivered + n_refused + n_no_reply + n_other_failed)"

func countDest(c *Counts) []any {
	out := make([]any, NumOutcomes)
	for i := range c {
		out[i] = &c[i]
	}
	return out
}

// ---- deltas ----

type cellKey struct {
	level int
	cell  int64
}

type regionDelta struct {
	counts     Counts
	located    int64
	sx, sy, sz float64
}

// Deltas collects the changes of a batch of SIMs to the running totals.
type Deltas struct {
	cells   map[cellKey]*Counts
	regions map[string]*regionDelta
	totals  [2]Counts // [unlocated, located]
	touched [2]bool
}

// NewDeltas returns an empty batch.
func NewDeltas() *Deltas {
	return &Deltas{cells: map[cellKey]*Counts{}, regions: map[string]*regionDelta{}}
}

// Empty reports whether the batch changes nothing.
func (d *Deltas) Empty() bool { return !d.touched[0] && !d.touched[1] }

// Add counts one SIM (sign +1) or takes it out (sign -1). cell 0 means no
// position.
func (d *Deltas) Add(cell int64, region string, o Outcome, sign int64) {
	loc := 0
	if cell != 0 {
		loc = 1
	}
	d.totals[loc][o] += sign
	d.touched[loc] = true
	if cell != 0 {
		for _, l := range Levels {
			k := cellKey{l, Parent(cell, l)}
			c := d.cells[k]
			if c == nil {
				c = &Counts{}
				d.cells[k] = c
			}
			c[o] += sign
		}
	}
	if region != "" {
		r := d.regions[region]
		if r == nil {
			r = &regionDelta{}
			d.regions[region] = r
		}
		r.counts[o] += sign
		if cell != 0 {
			x, y, z := unitVector(cell)
			r.located += sign
			r.sx += float64(sign) * x
			r.sy += float64(sign) * y
			r.sz += float64(sign) * z
		}
	}
}

// Move records a SIM that went from one place and outcome to another.
func (d *Deltas) Move(fromCell int64, fromRegion string, from Outcome, toCell int64, toRegion string, to Outcome) {
	if fromCell == toCell && fromRegion == toRegion && from == to {
		return
	}
	d.Add(fromCell, fromRegion, from, -1)
	d.Add(toCell, toRegion, to, +1)
}

// execer is a *sql.Tx or *sql.DB.
type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// Apply adds the batch to the running totals of campaign in t, stamped with a
// new change number, which it returns.
func (d *Deltas) Apply(ctx context.Context, tx execer, t Tables, campaign string) (int64, error) {
	if d.Empty() {
		return 0, nil
	}
	var seq int64
	if err := tx.QueryRowContext(ctx, "SELECT nextval('geo_change_seq')").Scan(&seq); err != nil {
		return 0, fmt.Errorf("change number: %w", err)
	}
	add := func(cols string) string {
		var b strings.Builder
		for i, c := range strings.Split(cols, ", ") {
			if i > 0 {
				b.WriteString(", ")
			}
			fmt.Fprintf(&b, "%s = t.%s + EXCLUDED.%s", c, c, c)
		}
		return b.String()
	}

	if len(d.cells) > 0 {
		levels := make([]int16, 0, len(d.cells))
		cells := make([]int64, 0, len(d.cells))
		var cols [NumOutcomes][]int64
		for k, c := range d.cells {
			levels = append(levels, int16(k.level))
			cells = append(cells, k.cell)
			for i := range cols {
				cols[i] = append(cols[i], c[i])
			}
		}
		args := []any{campaign, seq, levels, cells}
		for i := range cols {
			args = append(args, cols[i])
		}
		q := fmt.Sprintf(`INSERT INTO %s AS t (campaign_id, level, cell, %s, changed_seq)
			SELECT $1::uuid, u.l, u.c, u.a0, u.a1, u.a2, u.a3, u.a4, u.a5, u.a6, u.a7, $2
			FROM unnest($3::smallint[], $4::bigint[], $5::bigint[], $6::bigint[], $7::bigint[], $8::bigint[],
			            $9::bigint[], $10::bigint[], $11::bigint[], $12::bigint[]) AS u(l, c, a0, a1, a2, a3, a4, a5, a6, a7)
			ON CONFLICT (campaign_id, level, cell) DO UPDATE SET %s, changed_seq = EXCLUDED.changed_seq`,
			t.Cells, countCols, add(countCols))
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			return 0, fmt.Errorf("cell totals: %w", err)
		}
	}

	if len(d.regions) > 0 {
		names := make([]string, 0, len(d.regions))
		var cols [NumOutcomes][]int64
		var located []int64
		var sx, sy, sz []float64
		for name, r := range d.regions {
			names = append(names, name)
			for i := range cols {
				cols[i] = append(cols[i], r.counts[i])
			}
			located = append(located, r.located)
			sx, sy, sz = append(sx, r.sx), append(sy, r.sy), append(sz, r.sz)
		}
		args := []any{campaign, seq, names}
		for i := range cols {
			args = append(args, cols[i])
		}
		args = append(args, located, sx, sy, sz)
		q := fmt.Sprintf(`INSERT INTO %s AS t (campaign_id, region, %s, located, sx, sy, sz, changed_seq)
			SELECT $1::uuid, u.r, u.a0, u.a1, u.a2, u.a3, u.a4, u.a5, u.a6, u.a7, u.lo, u.x, u.y, u.z, $2
			FROM unnest($3::text[], $4::bigint[], $5::bigint[], $6::bigint[], $7::bigint[], $8::bigint[],
			            $9::bigint[], $10::bigint[], $11::bigint[], $12::bigint[], $13::float8[], $14::float8[], $15::float8[])
			     AS u(r, a0, a1, a2, a3, a4, a5, a6, a7, lo, x, y, z)
			ON CONFLICT (campaign_id, region) DO UPDATE SET %s, changed_seq = EXCLUDED.changed_seq`,
			t.Regions, countCols, add(countCols+", located, sx, sy, sz"))
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			return 0, fmt.Errorf("region totals: %w", err)
		}
	}

	for loc := 0; loc < 2; loc++ {
		if !d.touched[loc] {
			continue
		}
		c := d.totals[loc]
		args := []any{campaign, loc == 1, seq}
		for i := range c {
			args = append(args, c[i])
		}
		q := fmt.Sprintf(`INSERT INTO %s AS t (campaign_id, located, %s, changed_seq)
			VALUES ($1, $2, $4, $5, $6, $7, $8, $9, $10, $11, $3)
			ON CONFLICT (campaign_id, located) DO UPDATE SET %s, changed_seq = EXCLUDED.changed_seq`,
			t.Totals, countCols, add(countCols))
		if _, err := tx.ExecContext(ctx, q, args...); err != nil {
			return 0, fmt.Errorf("campaign totals: %w", err)
		}
	}
	return seq, nil
}

// ---- reads ----

// Store reads the running totals.
type Store struct{ db *sql.DB }

// NewStore wraps the engine's database.
func NewStore(db *sql.DB) *Store { return &Store{db: db} }

// DB is the database.
func (s *Store) DB() *sql.DB { return s.db }

// Totals returns a campaign's counts with and without a position, and the
// newest change number of its totals.
func (s *Store) Totals(ctx context.Context, t Tables, campaign string) (located, unlocated Counts, seq int64, err error) {
	rows, err := s.db.QueryContext(ctx, fmt.Sprintf(`SELECT located, %s, changed_seq FROM %s WHERE campaign_id = $1`, countCols, t.Totals), campaign)
	if err != nil {
		return located, unlocated, 0, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var loc bool
		var c Counts
		var sq int64
		dest := append([]any{&loc}, countDest(&c)...)
		if err := rows.Scan(append(dest, &sq)...); err != nil {
			return located, unlocated, 0, err
		}
		if loc {
			located = c
		} else {
			unlocated = c
		}
		if sq > seq {
			seq = sq
		}
	}
	return located, unlocated, seq, rows.Err()
}

// cellFilter builds the WHERE clause of a cell query.
func cellFilter(level int, ranges []Range, since int64) (string, []any) {
	var b strings.Builder
	args := []any{nil, level}
	b.WriteString("campaign_id = $1 AND level = $2")
	if since > 0 {
		args = append(args, since)
		fmt.Fprintf(&b, " AND changed_seq > $%d", len(args))
	}
	if len(ranges) > 0 {
		b.WriteString(" AND (")
		for i, r := range ranges {
			if i > 0 {
				b.WriteString(" OR ")
			}
			args = append(args, r.Min, r.Max)
			fmt.Fprintf(&b, "cell BETWEEN $%d AND $%d", len(args)-1, len(args))
		}
		b.WriteString(")")
	}
	return b.String(), args
}

// CountCells counts the cells at level inside ranges (nil: everywhere).
func (s *Store) CountCells(ctx context.Context, t Tables, campaign string, level int, ranges []Range) (int, error) {
	where, args := cellFilter(level, ranges, 0)
	args[0] = campaign
	var n int
	err := s.db.QueryRowContext(ctx, fmt.Sprintf("SELECT count(*) FROM %s WHERE %s", t.Cells, where), args...).Scan(&n)
	return n, err
}

// Cells returns the cells at level inside ranges that changed after since
// (0: all), at most limit.
func (s *Store) Cells(ctx context.Context, t Tables, campaign string, level int, ranges []Range, since int64, limit int) ([]CellCounts, int64, error) {
	where, args := cellFilter(level, ranges, since)
	args[0] = campaign
	q := fmt.Sprintf("SELECT cell, %s, changed_seq FROM %s WHERE %s LIMIT %d", countCols, t.Cells, where, limit)
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()
	var out []CellCounts
	var maxSeq int64
	for rows.Next() {
		c := CellCounts{Level: level}
		var seq int64
		dest := append([]any{&c.Cell}, countDest(&c.Counts)...)
		if err := rows.Scan(append(dest, &seq)...); err != nil {
			return nil, 0, err
		}
		if seq > maxSeq {
			maxSeq = seq
		}
		out = append(out, c)
	}
	return out, maxSeq, rows.Err()
}

// IssueCells returns the cells at IssueLevels with at least minSettled SIMs
// with a final result.
func (s *Store) IssueCells(ctx context.Context, t Tables, campaign string, minSettled int64) ([]CellCounts, error) {
	levels := make([]int16, len(IssueLevels))
	for i, l := range IssueLevels {
		levels[i] = int16(l)
	}
	q := fmt.Sprintf("SELECT level, cell, %s FROM %s WHERE campaign_id = $1 AND level = ANY($2::smallint[]) AND %s >= $3",
		countCols, t.Cells, settledExpr)
	rows, err := s.db.QueryContext(ctx, q, campaign, levels, minSettled)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []CellCounts
	for rows.Next() {
		var c CellCounts
		var lvl int16
		if err := rows.Scan(append([]any{&lvl, &c.Cell}, countDest(&c.Counts)...)...); err != nil {
			return nil, err
		}
		c.Level = int(lvl)
		out = append(out, c)
	}
	return out, rows.Err()
}

// Regions returns the region totals of a campaign.
func (s *Store) Regions(ctx context.Context, t Tables, campaign string) ([]RegionCounts, error) {
	q := fmt.Sprintf("SELECT region, %s, located, sx, sy, sz FROM %s WHERE campaign_id = $1", countCols, t.Regions)
	rows, err := s.db.QueryContext(ctx, q, campaign)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []RegionCounts
	for rows.Next() {
		var r RegionCounts
		dest := append([]any{&r.Region}, countDest(&r.Counts)...)
		if err := rows.Scan(append(dest, &r.LocatedSIM, &r.X, &r.Y, &r.Z)...); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

// Shared is how often one value of an attribute occurs among an issue's failed SIMs.
type Shared struct {
	Attribute string  `json:"attribute"` // region, switch, radio_cell, card_type
	Value     string  `json:"value"`
	SIMs      int64   `json:"sims"`
	Share     float64 `json:"share"`
}

// SharedAttributes returns, for the SIMs failed with o inside cells (or in
// region when cells is empty), the most common value of each attribute.
func (s *Store) SharedAttributes(ctx context.Context, t Tables, campaign string, o Outcome, cells []int64, region string) ([]Shared, error) {
	var b strings.Builder
	args := []any{campaign, int16(o)}
	if len(cells) > 0 {
		b.WriteString("(")
		for i, c := range cells {
			if i > 0 {
				b.WriteString(" OR ")
			}
			r := CellRange(c)
			args = append(args, r.Min, r.Max)
			fmt.Fprintf(&b, "cell BETWEEN $%d AND $%d", len(args)-1, len(args))
		}
		b.WriteString(")")
	} else {
		args = append(args, region)
		fmt.Fprintf(&b, "region = $%d", len(args))
	}
	q := fmt.Sprintf(`SELECT GROUPING(region), GROUPING(switch_gt), GROUPING(radio_cell), GROUPING(card_type),
			COALESCE(region, ''), COALESCE(switch_gt, ''), COALESCE(radio_cell, ''), COALESCE(card_type, ''), count(*)
		FROM %s WHERE campaign_id = $1 AND outcome = $2 AND %s
		GROUP BY GROUPING SETS ((region), (switch_gt), (radio_cell), (card_type), ())`, t.SIMs, b.String())
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	best := map[string]Shared{}
	var total int64
	for rows.Next() {
		var g [4]int
		var v [4]string
		var n int64
		if err := rows.Scan(&g[0], &g[1], &g[2], &g[3], &v[0], &v[1], &v[2], &v[3], &n); err != nil {
			return nil, err
		}
		if g == [4]int{1, 1, 1, 1} {
			total = n
			continue
		}
		for i, attr := range []string{"region", "switch", "radio_cell", "card_type"} {
			if g[i] != 0 || v[i] == "" {
				continue
			}
			if cur, ok := best[attr]; !ok || n > cur.SIMs {
				best[attr] = Shared{Attribute: attr, Value: v[i], SIMs: n}
			}
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	var out []Shared
	for _, attr := range []string{"radio_cell", "switch", "card_type", "region"} {
		if sh, ok := best[attr]; ok && total > 0 {
			sh.Share = float64(sh.SIMs) / float64(total)
			out = append(out, sh)
		}
	}
	return out, nil
}
