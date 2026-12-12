package geo

import (
	"math"

	"github.com/golang/geo/s1"
	"github.com/golang/geo/s2"
)

// The map grid is S2 (github.com/golang/geo): a hierarchy of cells on the
// sphere, each split into four at the next level. Within a level the cell
// areas differ by at most a factor of about two, like H3, which is close
// enough to equal area for counts and rates; the search for local issues
// compares rates, so the area does not bias it. S2 is pure Go, so the engine
// stays a static binary.
//
// A SIM's position is stored as its leaf cell (level 30, about 1 cm); the
// running totals are kept at the levels in Levels.

// Levels are the grid levels with running totals. The average cell edge is
// about 2 200 km at level 2, 550 km at 4, 140 km at 6, 35 km at 8, 9 km at 10
// and 2.2 km at 12 (one radio cell in a town).
var Levels = []int{2, 4, 6, 8, 10, 12}

// IssueLevels are the levels at which cells are tested for local issues.
var IssueLevels = []int{8, 10}

// MaxCells is the most cells one response carries; a finer level that would
// give more is answered with a coarser one.
const MaxCells = 20000

// IsLevel reports whether level has running totals.
func IsLevel(level int) bool {
	for _, l := range Levels {
		if l == level {
			return true
		}
	}
	return false
}

// LeafCell returns the leaf cell of a position, as stored (int64 with the
// bits of the S2 cell id).
func LeafCell(lat, lon float64) int64 {
	return int64(s2.CellIDFromLatLng(s2.LatLngFromDegrees(lat, lon)))
}

// Parent returns the cell at level that contains cell.
func Parent(cell int64, level int) int64 {
	return int64(s2.CellID(uint64(cell)).Parent(level))
}

// Center returns the centre of a cell in degrees.
func Center(cell int64) (lat, lon float64) {
	ll := s2.CellID(uint64(cell)).LatLng()
	return ll.Lat.Degrees(), ll.Lng.Degrees()
}

// Token is the short text form of a cell used in the API.
func Token(cell int64) string { return s2.CellID(uint64(cell)).ToToken() }

// ParseToken reads a cell token. ok is false for anything that is not a valid
// cell at one of Levels.
func ParseToken(tok string) (cell int64, level int, ok bool) {
	id := s2.CellIDFromToken(tok)
	if !id.IsValid() || !IsLevel(id.Level()) {
		return 0, 0, false
	}
	return int64(id), id.Level(), true
}

// LevelOf returns the level of a stored cell.
func LevelOf(cell int64) int { return s2.CellID(uint64(cell)).Level() }

// Range is an inclusive range of stored cell values: every cell (at any
// level) inside one cell of a covering. Both ends lie on the same cube face,
// so the int64 order of the stored values matches.
type Range struct{ Min, Max int64 }

// CellRange returns the range of every cell inside cell.
func CellRange(cell int64) Range {
	id := s2.CellID(uint64(cell))
	return Range{int64(id.RangeMin()), int64(id.RangeMax())}
}

// ViewRanges covers the cap around (lat, lon) with radius degrees (a view of
// the globe) with at most 24 ranges. A radius of 90 or more covers the whole
// sphere: no ranges.
func ViewRanges(lat, lon, radius float64) []Range {
	if radius >= 90 {
		return nil
	}
	c := s2.CapFromCenterAngle(s2.PointFromLatLng(s2.LatLngFromDegrees(lat, lon)), s1.Angle(radius*math.Pi/180))
	rc := &s2.RegionCoverer{MinLevel: 0, MaxLevel: 12, MaxCells: 24}
	var out []Range
	for _, id := range rc.Covering(c) {
		out = append(out, Range{int64(id.RangeMin()), int64(id.RangeMax())})
	}
	return out
}

// unitVector returns the position of a cell centre as a unit vector, which
// can be summed and averaged over any area (also across the date line).
func unitVector(cell int64) (x, y, z float64) {
	p := s2.CellID(uint64(cell)).Point()
	return p.X, p.Y, p.Z
}

// vectorLatLon turns a sum of unit vectors back into a position.
func vectorLatLon(x, y, z float64) (lat, lon float64, ok bool) {
	n := math.Sqrt(x*x + y*y + z*z)
	if n < 1e-9 {
		return 0, 0, false
	}
	ll := s2.LatLngFromPoint(s2.PointFromCoords(x, y, z))
	return ll.Lat.Degrees(), ll.Lng.Degrees(), true
}

// neighbours returns the cells that touch cell (edges and corners) at its level.
func neighbours(cell int64) []int64 {
	id := s2.CellID(uint64(cell))
	var out []int64
	for _, n := range id.AllNeighbors(id.Level()) {
		out = append(out, int64(n))
	}
	return out
}

// distanceKm is the great-circle distance between two positions.
func distanceKm(lat1, lon1, lat2, lon2 float64) float64 {
	a := s2.LatLngFromDegrees(lat1, lon1)
	b := s2.LatLngFromDegrees(lat2, lon2)
	return a.Distance(b).Radians() * earthRadiusKm
}

const earthRadiusKm = 6371.0

// cellRadiusKm is about half the edge of a cell at level.
func cellRadiusKm(level int) float64 {
	return s2.AvgEdgeMetric.Value(level) * earthRadiusKm / 2
}
