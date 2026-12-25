// Package plot renders the simulation report to PNG with gonum/plot.
package plot

import (
	"fmt"
	"image/color"
	"path/filepath"

	"gonum.org/v1/plot"
	"gonum.org/v1/plot/plotter"
	"gonum.org/v1/plot/vg"
	"gonum.org/v1/plot/vg/draw"

	"github.com/shubhanshumishra/n13-experimentation-platform/internal/sim"
)

var (
	red   = color.RGBA{R: 200, G: 60, B: 60, A: 255}
	blue  = color.RGBA{R: 50, G: 90, B: 200, A: 255}
	green = color.RGBA{R: 40, G: 150, B: 80, A: 255}
	grey  = color.RGBA{R: 130, G: 130, B: 130, A: 255}
)

// All writes every figure for an A/A report and an A/B (effect) report.
func All(dir string, aa, ab sim.Report) ([]string, error) {
	var out []string
	for _, f := range []struct {
		name string
		fn   func(string) error
	}{
		{"fpr_bars.png", func(p string) error { return rateBars(p, aa, "False-positive rate, A/A", "FPR") }},
		{"power_bars.png", func(p string) error {
			return rateBars(p, ab, fmt.Sprintf("Power, true effect %.2f", ab.Params.Effect), "power")
		}},
		{"fpr_by_peek.png", func(p string) error { return cumulative(p, aa, "Cumulative false positives vs. peeks (A/A)") }},
	} {
		path := filepath.Join(dir, f.name)
		if err := f.fn(path); err != nil {
			return out, err
		}
		out = append(out, path)
	}
	return out, nil
}

func rateBars(path string, r sim.Report, title, ylabel string) error {
	p := plot.New()
	p.Title.Text = fmt.Sprintf("%s (n=%d experiments, %d peeks)", title, r.Params.Experiments, len(r.PeekN))
	p.Y.Label.Text = ylabel
	p.Y.Min, p.Y.Max = 0, 1
	rates := []sim.Rate{r.FixedFinal, r.FixedPeeking, r.CUPEDFixed}
	labels := []string{"fixed, read once", "fixed, stop at first p<alpha", "CUPED, read once"}
	colors := []color.Color{grey, red, green}
	maxY := 0.0
	for i, rt := range rates {
		b, err := plotter.NewBarChart(plotter.Values{rt.Rate}, vg.Points(40))
		if err != nil {
			return err
		}
		b.Color = colors[i]
		b.Offset = vg.Points(float64(i-1) * 50)
		p.Add(b)
		if rt.CIHigh > maxY {
			maxY = rt.CIHigh
		}
	}
	p.Y.Max = minf(1, maxY*1.15+0.02)
	p.NominalX("")
	line, err := plotter.NewLine(plotter.XYs{{X: -0.5, Y: r.Params.Alpha}, {X: 0.5, Y: r.Params.Alpha}})
	if err != nil {
		return err
	}
	line.Color = blue
	line.Dashes = []vg.Length{vg.Points(4), vg.Points(3)}
	p.Add(line)
	p.Legend.Top = true
	p.Legend.Left = true
	for i := range labels {
		p.Legend.Add(fmt.Sprintf("%s: %.3f [%.3f, %.3f]", labels[i], rates[i].Rate, rates[i].CILow, rates[i].CIHigh), &swatch{colors[i]})
	}
	p.Legend.Add(fmt.Sprintf("alpha = %.2f", r.Params.Alpha), &swatch{blue})
	p.X.Tick.Marker = plot.ConstantTicks(nil)
	return p.Save(7*vg.Inch, 4.5*vg.Inch, path)
}

func cumulative(path string, r sim.Report, title string) error {
	p := plot.New()
	p.Title.Text = title
	p.X.Label.Text = "users observed (both arms)"
	p.Y.Label.Text = "fraction of experiments rejected so far"
	f := make(plotter.XYs, len(r.PeekN))
	for i := range r.PeekN {
		f[i] = plotter.XY{X: float64(r.PeekN[i]), Y: r.FixedCumulative[i]}
	}
	lf, err := plotter.NewLine(f)
	if err != nil {
		return err
	}
	lf.Color, lf.Width = red, vg.Points(2)
	al, _ := plotter.NewLine(plotter.XYs{{X: 0, Y: r.Params.Alpha}, {X: float64(r.Params.Users), Y: r.Params.Alpha}})
	al.Color = grey
	al.Dashes = []vg.Length{vg.Points(4), vg.Points(3)}
	p.Add(lf, al)
	p.Legend.Add("fixed-horizon t-test, stop at first p<alpha", lf)
	p.Legend.Add("alpha", al)
	p.Legend.Top, p.Legend.Left = true, true
	p.Y.Min = 0
	return p.Save(7*vg.Inch, 4.5*vg.Inch, path)
}

type swatch struct{ c color.Color }

func (s *swatch) Thumbnail(c *draw.Canvas) {
	pts := []vg.Point{{X: c.Min.X, Y: c.Min.Y}, {X: c.Min.X, Y: c.Max.Y}, {X: c.Max.X, Y: c.Max.Y}, {X: c.Max.X, Y: c.Min.Y}}
	c.FillPolygon(s.c, pts)
}

func minf(a, b float64) float64 {
	if a < b {
		return a
	}
	return b
}
