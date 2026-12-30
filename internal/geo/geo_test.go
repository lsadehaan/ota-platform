package geo

import (
	"encoding/hex"
	"math"
	"testing"
)

func TestClassify(t *testing.T) {
	cases := []struct {
		status, err, por string
		want             Outcome
	}{
		{"pending", "", "", NotStarted},
		{"queued", "", "", NotStarted},
		{"awaiting_dlr", "", "", Waiting},
		{"awaiting_por", "not delivered (UNKNOWN); waiting for the card's answer", "", Waiting},
		{"in_session", "", "", Waiting},
		{"completed", "", `{"ok":true}`, Done},
		{"skipped", "aborted", "", Skipped},
		{"unknown", "no proof of receipt from the card within 120 s", "", NoReply},
		{"failed", "", `{"ok":false,"status_code":1}`, Refused},
		{"failed", "not delivered (UNDELIV), error 027", "", NotDelivered},
		{"failed", "no delivery report within 120 s", "", NoReply},
		{"failed", "no proof of receipt from the card within 120 s", "", NoReply},
		{"failed", "the card did not open an admin session within 60 s", "", NoReply},
		{"failed", "the SMSC refused the message, error 008", "", OtherFailed},
		{"failed", "cannot build the secured packet: no key", "", OtherFailed},
	}
	for _, c := range cases {
		if got := Classify(c.status, c.err, []byte(c.por)); got != c.want {
			t.Errorf("Classify(%q, %q, %q) = %v, want %v", c.status, c.err, c.por, got, c.want)
		}
	}
}

func TestParseLocationInfo(t *testing.T) {
	cases := []struct {
		name, hex string
		want      RadioCell
	}{
		// GSM: MCC 001, MNC 01, LAC 0x1234, CI 0x5678.
		{"gsm", "1307" + "00f110" + "1234" + "5678", RadioCell{1, 1, 0x1234, 0x5678, "GSM"}},
		// UTRAN with access technology: MCC 724, MNC 05 (27 F4 50), LAC 0x00AA, C-id 0x0102, RNC-id 0x0345.
		{"utran", "3f0103" + "9309" + "27f450" + "00aa" + "0102" + "0345", RadioCell{724, 5, 0xAA, 0x0345<<16 | 0x0102, "UMTS"}},
		// E-UTRAN: MCC 310, MNC 410 (13 00 14), TAC 0x0BEE, ECI 0x1234567 followed by F.
		{"eutran", "1309" + "130014" + "0bee" + "1234567f" + "3f0108", RadioCell{310, 410, 0x0BEE, 0x1234567, "LTE"}},
		// NG-RAN: TAC 0x000102, NCI 0x123456789 followed by F.
		{"ngran", "3f010a" + "130b" + "00f110" + "000102" + "123456789f", RadioCell{1, 1, 0x102, 0x123456789, "NR"}},
	}
	for _, c := range cases {
		b, _ := hex.DecodeString(c.hex)
		got, ok := ParseLocationInfo(b)
		if !ok || got != c.want {
			t.Errorf("%s: got %+v %v, want %+v", c.name, got, ok, c.want)
		}
	}
	for _, bad := range []string{"", "9000", "1305aabbccddee", "13070102", "1307aaf110123456ff"} {
		b, _ := hex.DecodeString(bad)
		if _, ok := ParseLocationInfo(b); ok {
			t.Errorf("%q: parsed, want ok false", bad)
		}
	}
}

func TestSwitchTable(t *testing.T) {
	tab := NewSwitchTable([]Switch{
		{GTPrefix: "5511", Name: "A", Region: "R1"},
		{GTPrefix: "551199", Name: "B", Region: "R2"},
	})
	for gt, want := range map[string]string{"+55 11 9900 0001": "B", "5511800": "A", "5512": ""} {
		sw, ok := tab.Lookup(gt)
		if (want == "") == ok || sw.Name != want {
			t.Errorf("Lookup(%q) = %q %v, want %q", gt, sw.Name, ok, want)
		}
	}
}

func TestGrid(t *testing.T) {
	cell := LeafCell(-23.55, -46.63)
	lat, lon := Center(cell)
	if math.Abs(lat+23.55) > 1e-6 || math.Abs(lon+46.63) > 1e-6 {
		t.Fatalf("leaf centre %f %f", lat, lon)
	}
	for _, l := range Levels {
		p := Parent(cell, l)
		if LevelOf(p) != l {
			t.Fatalf("level %d parent has level %d", l, LevelOf(p))
		}
		r := CellRange(p)
		if cell < r.Min || cell > r.Max {
			t.Fatalf("level %d range does not hold the leaf", l)
		}
		got, lvl, ok := ParseToken(Token(p))
		if !ok || got != p || lvl != l {
			t.Fatalf("token round trip at level %d", l)
		}
	}
	// A view of 10 degrees around the cell holds it; one on the other side does not.
	in := func(ranges []Range, c int64) bool {
		for _, r := range ranges {
			if c >= r.Min && c <= r.Max {
				return true
			}
		}
		return false
	}
	if !in(ViewRanges(-20, -45, 10), Parent(cell, 8)) {
		t.Error("view near the cell does not hold it")
	}
	if in(ViewRanges(40, 120, 10), Parent(cell, 8)) {
		t.Error("view on the other side holds the cell")
	}
	if ViewRanges(0, 0, 90) != nil {
		t.Error("a whole-globe view should have no ranges")
	}
}

func TestPoissonUpperTail(t *testing.T) {
	// P(X >= 1 | 2) = 1 - e^-2; P(X >= 3 | 1) = 1 - e^-1 (1 + 1 + 1/2).
	if got, want := poissonUpperTail(1, 2), 1-math.Exp(-2); math.Abs(got-want) > 1e-12 {
		t.Errorf("P(X>=1|2) = %g, want %g", got, want)
	}
	if got, want := poissonUpperTail(3, 1), 1-math.Exp(-1)*2.5; math.Abs(got-want) > 1e-12 {
		t.Errorf("P(X>=3|1) = %g, want %g", got, want)
	}
	// Large: continued fraction branch, compared with the series of the lower part.
	lower := 0.0
	term := math.Exp(-100.0)
	for k := 0; k < 90; k++ {
		lower += term
		term *= 100.0 / float64(k+1)
	}
	if got := poissonUpperTail(90, 100); math.Abs(got-(1-lower)) > 1e-9 {
		t.Errorf("P(X>=90|100) = %g, want %g", got, 1-lower)
	}
	if p := poissonUpperTail(60, 10); p > 1e-20 {
		t.Errorf("P(X>=60|10) = %g, want tiny", p)
	}
}

// grid builds level-8 and level-10 cell counts from SIM positions.
func gridCounts(sims []struct {
	lat, lon float64
	o        Outcome
}) ([]CellCounts, Counts) {
	byCell := map[cellKey]*Counts{}
	var total Counts
	for _, s := range sims {
		leaf := LeafCell(s.lat, s.lon)
		total[s.o]++
		for _, l := range IssueLevels {
			k := cellKey{l, Parent(leaf, l)}
			if byCell[k] == nil {
				byCell[k] = &Counts{}
			}
			byCell[k][s.o]++
		}
	}
	var out []CellCounts
	for k, c := range byCell {
		out = append(out, CellCounts{Cell: k.cell, Level: k.level, Counts: *c})
	}
	return out, total
}

func TestFindAreas(t *testing.T) {
	type sim = struct {
		lat, lon float64
		o        Outcome
	}
	var sims []sim
	r := splitmix(7)
	// 200 000 SIMs over a 10 x 10 degree square with 1% refused, and a hot
	// spot of 3 000 SIMs within 10 km with 12% refused.
	for i := 0; i < 200000; i++ {
		o := Done
		if r.float() < 0.01 {
			o = Refused
		}
		sims = append(sims, sim{-30 + 10*r.float(), -50 + 10*r.float(), o})
	}
	for i := 0; i < 3000; i++ {
		o := Done
		if r.float() < 0.12 {
			o = Refused
		}
		sims = append(sims, sim{-23.55 + 0.05*r.normal(), -46.63 + 0.05*r.normal(), o})
	}
	cells, total := gridCounts(sims)
	areas := FindAreas(cells, total, DefaultDetect)
	if len(areas) != 1 {
		t.Fatalf("found %d areas, want 1: %+v", len(areas), areas)
	}
	a := areas[0]
	if a.Outcome != Refused || a.Ratio < 5 || distanceKm(a.Lat, a.Lon, -23.55, -46.63) > 20 {
		t.Errorf("area %+v", a)
	}
	// Without the hot spot nothing is flagged.
	cells, total = gridCounts(sims[:200000])
	if areas := FindAreas(cells, total, DefaultDetect); len(areas) != 0 {
		t.Errorf("found %d areas in uniform data, want 0: %+v", len(areas), areas[0])
	}
}

func TestDeltasMove(t *testing.T) {
	d := NewDeltas()
	a, b := LeafCell(10, 10), LeafCell(-10, -10)
	d.Add(a, "R1", NotStarted, +1)
	d.Move(a, "R1", NotStarted, a, "R1", Waiting)
	d.Move(a, "R1", Waiting, b, "R2", Done)
	d.Move(b, "R2", Done, b, "R2", Done) // no change
	if d.totals[1][Done] != 1 || d.totals[1][NotStarted] != 0 || d.totals[1][Waiting] != 0 {
		t.Errorf("totals %v", d.totals[1])
	}
	if c := d.cells[cellKey{6, Parent(a, 6)}]; c.Total() != 0 {
		t.Errorf("old cell keeps %v", c)
	}
	if c := d.cells[cellKey{6, Parent(b, 6)}]; c[Done] != 1 {
		t.Errorf("new cell %v", c)
	}
	if r := d.regions["R2"]; r.located != 1 || r.counts[Done] != 1 {
		t.Errorf("region %+v", r)
	}
}

func TestSimModel(t *testing.T) {
	m := newSimModel(42)
	a, b := m.sim(12345), m.sim(12345)
	if a != b {
		t.Fatal("a SIM must be the same on every draw")
	}
	issue := IssueSpec{Lat: -23.55, Lon: -46.63, RadiusKm: 50, Outcome: "refused", Rate: 1}
	s := simSIM{cell: LeafCell(-23.56, -46.62), region: "Region 1", card: "Batch A"}
	if o := m.outcome(1, s, []IssueSpec{issue}, issue.AddedAt.Add(1)); o != Refused {
		t.Errorf("SIM in the issue area: %v", o)
	}
	issue.CardType = "Batch B"
	at := issue.AddedAt.Add(1)
	if m.outcome(1, s, []IssueSpec{issue}, at) != m.outcome(1, s, nil, at) {
		t.Error("an issue for another card type changed the outcome")
	}
}
