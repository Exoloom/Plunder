package web

import (
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Charts are inline SVG drawn on a 600×200 canvas stretched to the card, with HTML axes beside
// it so text never scales with the plot.
const (
	chartW = 600.0
	chartH = 200.0
)

type seriesKind int

const (
	area seriesKind = iota
	line
	bars
)

type point struct {
	T time.Time // bucket start
	V float64
}

type series struct {
	Name  string
	Class string // teal | gold
	Kind  seriesKind
	Glyph string // legend icon: down, up or "" for a swatch
	Now   string // current value for the legend
	Pts   []point
}

type chartPath struct {
	Class, D string
	Fill     bool // area fill using the chart's gradient
}

type chartRect struct{ Class, X, Y, W, H string }

type chartView struct {
	ID, Title, Desc string
	Unit            string
	Legend          []series
	YLabels         []string
	XLabels         []string
	Grid            string
	Paths           []chartPath
	Bars            []chartRect
	Empty           string
	Table           []chartRow
	TableHead       []string
}

type chartRow struct {
	At   string
	Vals []string
}

// chartSpec describes one chart over [from, to) in buckets of step.
type chartSpec struct {
	ID, Title, Unit string
	From, To        time.Time
	Step            time.Duration
	// Format renders a value in Unit for the description and the data table.
	Format func(float64) string
	// Empty explains a chart without any data.
	Empty  string
	Series []series
}

func buildChart(c chartSpec) chartView {
	v := chartView{ID: c.ID, Title: c.Title, Unit: c.Unit, Legend: c.Series}
	maxV := 0.0
	npts := 0
	for _, s := range c.Series {
		for _, p := range s.Pts {
			maxV = max(maxV, p.V)
			npts++
		}
	}
	if npts == 0 {
		v.Empty = c.Empty
		if v.Empty == "" {
			v.Empty = "No data yet"
		}
		return v
	}
	if npts == len(c.Series) && allSingle(c.Series) {
		// One bucket draws no line; say the value instead of plotting a dot.
		v.Empty = "Not enough data yet"
		return v
	}
	top := niceMax(maxV)
	for i := range 5 {
		v.YLabels = append(v.YLabels, axisNum(top*float64(4-i)/4))
	}
	v.Grid = "M0 0H600 M0 50H600 M0 100H600 M0 150H600 M0 200H600"
	span := c.To.Sub(c.From)
	for i := range 7 {
		tick := max(min(c.Step, time.Hour), time.Minute)
		t := c.From.Add(span * time.Duration(i) / 6).Round(tick).In(time.Local)
		switch {
		case span <= 26*time.Hour:
			v.XLabels = append(v.XLabels, t.Format("15:04"))
		default:
			v.XLabels = append(v.XLabels, t.Format("2 Jan"))
		}
	}
	x := func(t time.Time) float64 {
		return float64(t.Add(c.Step/2).Sub(c.From)) / float64(span) * chartW
	}
	y := func(val float64) float64 { return chartH - val/top*chartH }
	for si, s := range c.Series {
		if s.Kind == bars {
			w := float64(c.Step) / float64(span) * chartW * 0.7
			for _, p := range s.Pts {
				h := p.V / top * chartH
				if p.V > 0 {
					// A small value still shows that something happened in the bucket.
					h = max(h, 2)
				}
				v.Bars = append(v.Bars, chartRect{Class: s.Class, X: f1(x(p.T) - w/2), Y: f1(chartH - h), W: f1(max(w, 0.5)), H: f1(h)})
			}
			continue
		}
		// Unknown stretches stay gaps: a new segment starts wherever buckets are missing.
		var segs [][]point
		for i, p := range s.Pts {
			if i == 0 || p.T.Sub(s.Pts[i-1].T) > c.Step*3/2 {
				segs = append(segs, nil)
			}
			segs[len(segs)-1] = append(segs[len(segs)-1], p)
		}
		for _, seg := range segs {
			var b strings.Builder
			for i, p := range seg {
				if i == 0 {
					b.WriteString("M")
				} else {
					b.WriteString(" ")
				}
				b.WriteString(f1(x(p.T)) + "," + f1(y(p.V)))
			}
			if len(seg) == 1 {
				// A lone bucket still needs a visible mark.
				b.WriteString(" h0.01")
			}
			d := b.String()
			if s.Kind == area {
				v.Paths = append(v.Paths, chartPath{Fill: true, D: d + " V200 H" + f1(x(seg[0].T)) + " Z"})
			}
			cls := "series " + s.Class
			// A line drawn beside another signal is dashed, so the two differ by more than color.
			if s.Kind == line && si > 0 {
				cls = "series secondary " + s.Class
			}
			v.Paths = append(v.Paths, chartPath{Class: cls, D: d})
		}
	}
	v.Desc = describeChart(c)
	v.TableHead = []string{"Time"}
	byT := map[time.Time][]string{}
	var times []time.Time
	for si, s := range c.Series {
		v.TableHead = append(v.TableHead, s.Name+" ("+c.Unit+")")
		for _, p := range s.Pts {
			if _, ok := byT[p.T]; !ok {
				byT[p.T] = make([]string, len(c.Series))
				times = append(times, p.T)
			}
			byT[p.T][si] = c.Format(p.V)
		}
	}
	slices.SortFunc(times, time.Time.Compare)
	for _, t := range times {
		row := byT[t]
		for i := range row {
			if row[i] == "" {
				row[i] = "—"
			}
		}
		v.Table = append(v.Table, chartRow{At: t.In(time.Local).Format("2 Jan 15:04"), Vals: row})
	}
	return v
}

func allSingle(ss []series) bool {
	for _, s := range ss {
		if len(s.Pts) != 1 {
			return false
		}
	}
	return true
}

// describeChart states each series' peak and latest value, for the chart's accessible summary.
func describeChart(c chartSpec) string {
	var parts []string
	for _, s := range c.Series {
		if len(s.Pts) == 0 {
			parts = append(parts, s.Name+": no data.")
			continue
		}
		peak := s.Pts[0]
		for _, p := range s.Pts {
			if p.V > peak.V {
				peak = p
			}
		}
		last := s.Pts[len(s.Pts)-1]
		if len(s.Pts) == 1 {
			parts = append(parts, fmt.Sprintf("%s: %s %s at %s.", s.Name, c.Format(last.V), c.Unit, last.T.In(time.Local).Format("2 Jan 15:04")))
			continue
		}
		parts = append(parts, fmt.Sprintf("%s peaked at %s %s around %s; latest %s.", s.Name, c.Format(peak.V), c.Unit,
			peak.T.In(time.Local).Format("2 Jan 15:04"), c.Format(last.V)))
	}
	return strings.Join(parts, " ")
}

// niceMax rounds up to 1, 2 or 5 times a power of ten, so axis labels stay round.
func niceMax(v float64) float64 {
	if v <= 0 {
		return 1
	}
	exp := math.Pow(10, math.Floor(math.Log10(v)))
	for _, m := range []float64{1, 2, 5, 10} {
		if v <= m*exp*(1+1e-9) {
			return m * exp
		}
	}
	return 10 * exp
}

func axisNum(v float64) string {
	switch {
	case v == 0:
		return "0"
	case v >= 100:
		return strconv.FormatFloat(math.Round(v), 'f', -1, 64)
	default:
		// Quarters of 1, 2 or 5 times a power of ten: 1.25, 0.125.
		return trimFloat(v, 3)
	}
}

func f1(v float64) string { return strconv.FormatFloat(math.Round(v*10)/10, 'f', -1, 64) }

// byteUnit picks a binary unit that suits the largest value.
func byteUnit(maxBytes float64) (string, float64) {
	switch {
	case maxBytes >= 1<<30:
		return "GB", 1 << 30
	case maxBytes >= 1<<20:
		return "MB", 1 << 20
	default:
		return "KB", 1 << 10
	}
}
