package exposure

import (
	"context"
	"fmt"
	"os"
	"sort"
	"sync"
	"testing"
	"time"
)

func TestLoggerBatchesAndDrains(t *testing.T) {
	m := NewMemory()
	l := NewLogger(m, LoggerOptions{BatchSize: 1000, FlushInterval: time.Hour})
	for i := 0; i < 2500; i++ {
		l.LogExposure(Exposure{Unit: fmt.Sprint(i), Exp: "e", Variant: "a"})
		l.LogMetric(Metric{Unit: fmt.Sprint(i), Metric: "m", Value: 1})
	}
	l.Close() // flushes the partial batches
	e, mt := m.Len()
	if e != 2500 || mt != 2500 {
		t.Fatalf("stored %d exposures, %d metrics", e, mt)
	}
	if l.Flushed.Load() != 5000 || l.Dropped.Load() != 0 {
		t.Fatalf("flushed=%d dropped=%d", l.Flushed.Load(), l.Dropped.Load())
	}
}

type blockingSink struct {
	release chan struct{}
	mu      sync.Mutex
	n       int
}

func (b *blockingSink) WriteExposures(_ context.Context, rows []Exposure) error {
	<-b.release
	b.mu.Lock()
	b.n += len(rows)
	b.mu.Unlock()
	return nil
}
func (b *blockingSink) WriteMetrics(context.Context, []Metric) error { return nil }

func TestLoggerDropsInsteadOfBlocking(t *testing.T) {
	s := &blockingSink{release: make(chan struct{})}
	l := NewLogger(s, LoggerOptions{BatchSize: 1, QueueSize: 4, FlushInterval: time.Hour})
	done := make(chan struct{})
	go func() {
		for i := 0; i < 100; i++ {
			l.LogExposure(Exposure{Unit: "u", Exp: "e", Variant: "a"})
		}
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("LogExposure blocked")
	}
	if l.Dropped.Load() == 0 {
		t.Fatal("expected drops with a stuck sink")
	}
	close(s.release)
	l.Close()
}

func TestMemoryPrePostSplitAndFirstExposureWins(t *testing.T) {
	m := NewMemory()
	ctx := context.Background()
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	_ = m.WriteExposures(ctx, []Exposure{
		{Unit: "u1", Exp: "e", Variant: "A", TS: t0},
		{Unit: "u1", Exp: "e", Variant: "B", TS: t0.Add(time.Hour)}, // later, must lose
		{Unit: "u2", Exp: "e", Variant: "B", TS: t0},
		{Unit: "u3", Exp: "other", Variant: "A", TS: t0},
	})
	_ = m.WriteMetrics(ctx, []Metric{
		{Unit: "u1", Metric: "m", Value: 5, TS: t0.Add(-time.Minute)},  // pre
		{Unit: "u1", Metric: "m", Value: 7, TS: t0},                    // post (at exposure)
		{Unit: "u1", Metric: "m", Value: 1, TS: t0.Add(2 * time.Hour)}, // post
		{Unit: "u1", Metric: "x", Value: 99, TS: t0},                   // other metric
		{Unit: "u2", Metric: "m", Value: 2, TS: t0.Add(time.Second)},
		{Unit: "u9", Metric: "m", Value: 2, TS: t0}, // never exposed
	})
	counts, _ := m.VariantCounts(ctx, "e")
	if counts["A"] != 1 || counts["B"] != 1 {
		t.Fatalf("counts %v", counts)
	}
	rows, _ := m.UnitRows(ctx, "e", "m")
	want := []UnitRow{{Unit: "u1", Variant: "A", Post: 8, Pre: 5}, {Unit: "u2", Variant: "B", Post: 2}}
	if fmt.Sprint(rows) != fmt.Sprint(want) {
		t.Fatalf("rows %v want %v", rows, want)
	}
}

// TestClickHouseMatchesMemory writes the same data to both stores and checks
// the ClickHouse queries agree with the in-memory reference. Needs
// CLICKHOUSE_ADDR (and CLICKHOUSE_PASSWORD); skipped otherwise.
func TestClickHouseMatchesMemory(t *testing.T) {
	addr := os.Getenv("CLICKHOUSE_ADDR")
	if addr == "" {
		t.Skip("CLICKHOUSE_ADDR not set")
	}
	ctx := context.Background()
	ch, err := OpenClickHouse(ctx, addr, "spo26_n13_test")
	if err != nil {
		t.Fatal(err)
	}
	defer ch.Close()
	if err := ch.Truncate(ctx); err != nil {
		t.Fatal(err)
	}
	mem := NewMemory()
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var exps []Exposure
	var mets []Metric
	for i := 0; i < 3000; i++ {
		u := fmt.Sprintf("u%d", i)
		v := "control"
		if i%3 == 0 {
			v = "A"
		}
		ts := t0.Add(time.Duration(i) * time.Second)
		exps = append(exps, Exposure{Unit: u, Exp: "e", Variant: v, Layer: "l", TS: ts})
		mets = append(mets,
			Metric{Unit: u, Metric: "m", Value: float64(i % 7), TS: ts.Add(-time.Hour)},
			Metric{Unit: u, Metric: "m", Value: float64(i % 5), TS: ts.Add(time.Minute)})
	}
	for _, s := range []Sink{ch, mem} {
		if err := s.WriteExposures(ctx, exps); err != nil {
			t.Fatal(err)
		}
		if err := s.WriteMetrics(ctx, mets); err != nil {
			t.Fatal(err)
		}
	}
	c1, _ := ch.VariantCounts(ctx, "e")
	c2, _ := mem.VariantCounts(ctx, "e")
	if fmt.Sprint(c1) != fmt.Sprint(c2) {
		t.Fatalf("counts differ: %v vs %v", c1, c2)
	}
	r1, err := ch.UnitRows(ctx, "e", "m")
	if err != nil {
		t.Fatal(err)
	}
	r2, _ := mem.UnitRows(ctx, "e", "m")
	sort.Slice(r1, func(i, j int) bool { return r1[i].Unit < r1[j].Unit })
	if len(r1) != len(r2) {
		t.Fatalf("rows %d vs %d", len(r1), len(r2))
	}
	for i := range r1 {
		if r1[i] != r2[i] {
			t.Fatalf("row %d: %+v vs %+v", i, r1[i], r2[i])
		}
	}
}
