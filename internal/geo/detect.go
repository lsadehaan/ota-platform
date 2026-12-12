package geo

import (
	"math"
	"sort"
)

// DetectConfig holds the thresholds of the search for local issues.
type DetectConfig struct {
	MinSettled  int64   `json:"min_settled"`  // SIMs with a final result in the cell or region
	MinFailures int64   `json:"min_failures"` // failures of the kind in the cell or region
	MinRatio    float64 `json:"min_ratio"`    // the cell's rate over the rate everywhere else
	Alpha       float64 `json:"alpha"`        // false alarm level for the whole campaign (Bonferroni)
}

// DefaultDetect are the thresholds the API uses.
var DefaultDetect = DetectConfig{MinSettled: 30, MinFailures: 8, MinRatio: 3, Alpha: 0.001}

// CellCounts are the totals of one cell at one level.
type CellCounts struct {
	Cell   int64
	Level  int
	Counts Counts
}

// Test is the result of testing one area for one kind of failure.
type Test struct {
	Outcome  Outcome
	Settled  int64   // SIMs with a final result in the area
	Failures int64   // of them, failed this way
	Rate     float64 // Failures / Settled
	Baseline float64 // the same rate in the rest of the campaign
	Ratio    float64 // Rate / Baseline
	P        float64 // chance of this many failures or more at the baseline rate
}

// test compares an area's failures of kind o with the rest of the campaign.
// total holds the campaign's counts (the area included).
func test(o Outcome, area, total Counts) Test {
	n, x := area.Settled(), area[o]
	restN, restX := total.Settled()-n, total[o]-x
	t := Test{Outcome: o, Settled: n, Failures: x}
	if n > 0 {
		t.Rate = float64(x) / float64(n)
	}
	if restN <= 0 {
		t.Baseline = math.NaN()
		t.P = 1
		return t
	}
	t.Baseline = float64(restX) / float64(restN)
	// A rest without any such failure still has a rate above zero: half a
	// failure, so that the ratio stays finite and a handful of failures in a
	// small cell is not called an issue.
	floor := 0.5 / float64(restN)
	base := math.Max(t.Baseline, floor)
	t.Ratio = t.Rate / base
	t.P = poissonUpperTail(x, float64(n)*base)
	return t
}

// significant reports whether a test passes cfg with m tests in the campaign.
func (t Test) significant(cfg DetectConfig, m int) bool {
	if m < 1 {
		m = 1
	}
	return t.Settled >= cfg.MinSettled && t.Failures >= cfg.MinFailures &&
		t.Ratio >= cfg.MinRatio && t.P <= cfg.Alpha/float64(m)
}

// poissonUpperTail is P(X >= x) for X ~ Poisson(lambda): the regularised lower
// incomplete gamma function P(x, lambda). The Poisson tail is above the
// binomial one for the same mean, so the test errs on the side of no alarm.
func poissonUpperTail(x int64, lambda float64) float64 {
	if x <= 0 {
		return 1
	}
	if lambda <= 0 {
		return 0
	}
	a := float64(x)
	if lambda < a+1 {
		// Series.
		sum, term := 1/a, 1/a
		for n := 1; n < 10000; n++ {
			term *= lambda / (a + float64(n))
			sum += term
			if term < sum*1e-15 {
				break
			}
		}
		lg, _ := math.Lgamma(a)
		return math.Min(1, sum*math.Exp(-lambda+a*math.Log(lambda)-lg))
	}
	// Continued fraction for the upper part Q, then P = 1 - Q.
	const tiny = 1e-300
	b := lambda + 1 - a
	c := 1 / tiny
	d := 1 / b
	h := d
	for i := 1; i < 10000; i++ {
		an := -float64(i) * (float64(i) - a)
		b += 2
		d = an*d + b
		if math.Abs(d) < tiny {
			d = tiny
		}
		c = b + an/c
		if math.Abs(c) < tiny {
			c = tiny
		}
		d = 1 / d
		del := d * c
		h *= del
		if math.Abs(del-1) < 1e-15 {
			break
		}
	}
	lg, _ := math.Lgamma(a)
	q := math.Exp(-lambda+a*math.Log(lambda)-lg) * h
	return math.Max(0, 1-q)
}

// Area is a group of neighbouring cells flagged for the same kind of failure.
type Area struct {
	Test
	Cells     []int64 // disjoint cells that make up the area (coarsest flagged)
	Lat, Lon  float64 // centre, weighted by settled SIMs
	RadiusKm  float64
	PeakCell  int64 // the cell with the lowest P
	Counts    Counts
	TestCount int // tests made in the campaign (for the Bonferroni level)
}

// FindAreas tests every cell of cells (at IssueLevels) for every kind of
// failure against total, flags the significant ones and joins flagged cells
// of the same kind that touch or contain each other into areas, most
// significant first.
func FindAreas(cells []CellCounts, total Counts, cfg DetectConfig) []Area {
	m := 0
	for _, c := range cells {
		if c.Counts.Settled() >= cfg.MinSettled {
			m += len(Failures)
		}
	}
	type flag struct {
		cell  CellCounts
		test  Test
		index int
	}
	byKind := map[Outcome][]flag{}
	for _, c := range cells {
		if c.Counts.Settled() < cfg.MinSettled {
			continue
		}
		for _, o := range Failures {
			t := test(o, c.Counts, total)
			if t.significant(cfg, m) {
				byKind[o] = append(byKind[o], flag{cell: c, test: t})
			}
		}
	}

	var out []Area
	for _, o := range Failures {
		flags := byKind[o]
		if len(flags) == 0 {
			continue
		}
		index := make(map[int64]int, len(flags))
		for i := range flags {
			index[flags[i].cell.Cell] = i
		}
		parent := make([]int, len(flags))
		for i := range parent {
			parent[i] = i
		}
		var find func(int) int
		find = func(i int) int {
			for parent[i] != i {
				parent[i] = parent[parent[i]]
				i = parent[i]
			}
			return i
		}
		union := func(i, j int) { parent[find(i)] = find(j) }
		for i, f := range flags {
			for _, n := range neighbours(f.cell.Cell) {
				if j, ok := index[n]; ok {
					union(i, j)
				}
			}
			for _, l := range IssueLevels {
				if l < f.cell.Level {
					if j, ok := index[Parent(f.cell.Cell, l)]; ok {
						union(i, j)
					}
				}
			}
		}
		groups := map[int][]flag{}
		for i, f := range flags {
			groups[find(i)] = append(groups[find(i)], f)
		}
		for _, g := range groups {
			out = append(out, buildArea(o, g, total, index, m, func(f flag) (CellCounts, Test) { return f.cell, f.test }))
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].P != out[j].P {
			return out[i].P < out[j].P
		}
		return out[i].Failures > out[j].Failures
	})
	return out
}

// buildArea sums a group's disjoint cells (those without a flagged ancestor).
func buildArea[F any](o Outcome, group []F, total Counts, index map[int64]int, m int, get func(F) (CellCounts, Test)) Area {
	var a Area
	a.TestCount = m
	bestP := math.Inf(1)
	var sx, sy, sz float64
	type kept struct {
		cell int64
		lvl  int
	}
	var cells []kept
	for _, f := range group {
		c, t := get(f)
		if t.P < bestP {
			bestP, a.PeakCell = t.P, c.Cell
		}
		covered := false
		for _, l := range IssueLevels {
			if l < c.Level {
				if _, ok := index[Parent(c.Cell, l)]; ok {
					covered = true
				}
			}
		}
		if covered {
			continue
		}
		a.Counts.Add(c.Counts)
		cells = append(cells, kept{c.Cell, c.Level})
		x, y, z := unitVector(c.Cell)
		w := float64(c.Counts.Settled())
		sx, sy, sz = sx+w*x, sy+w*y, sz+w*z
	}
	a.Test = test(o, a.Counts, total)
	a.Lat, a.Lon, _ = vectorLatLon(sx, sy, sz)
	for _, c := range cells {
		a.Cells = append(a.Cells, c.cell)
		lat, lon := Center(c.cell)
		if d := distanceKm(a.Lat, a.Lon, lat, lon) + cellRadiusKm(c.lvl); d > a.RadiusKm {
			a.RadiusKm = d
		}
	}
	sort.Slice(a.Cells, func(i, j int) bool { return a.Cells[i] < a.Cells[j] })
	return a
}

// RegionCounts are the totals of one serving switch region.
type RegionCounts struct {
	Region     string
	Counts     Counts
	X, Y, Z    float64 // sum of the unit vectors of its located SIMs
	LocatedSIM int64
}

// RegionFlag is a region flagged for one kind of failure.
type RegionFlag struct {
	Test
	Region   string
	Lat, Lon float64
	HasPos   bool
}

// FindRegions tests every region for every kind of failure.
func FindRegions(regions []RegionCounts, total Counts, cfg DetectConfig) []RegionFlag {
	m := 0
	for _, r := range regions {
		if r.Counts.Settled() >= cfg.MinSettled {
			m += len(Failures)
		}
	}
	var out []RegionFlag
	for _, r := range regions {
		if r.Region == "" || r.Counts.Settled() < cfg.MinSettled {
			continue
		}
		for _, o := range Failures {
			t := test(o, r.Counts, total)
			if !t.significant(cfg, m) {
				continue
			}
			f := RegionFlag{Test: t, Region: r.Region}
			f.Lat, f.Lon, f.HasPos = vectorLatLon(r.X, r.Y, r.Z)
			out = append(out, f)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].P < out[j].P })
	return out
}
