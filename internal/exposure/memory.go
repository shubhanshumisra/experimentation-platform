package exposure

import (
	"context"
	"sort"
	"sync"
)

// Memory is a Sink and a Store backed by slices. It implements the same
// semantics as the ClickHouse queries (first exposure wins, pre/post split at
// the first exposure timestamp) so that tests and the simulation can run
// without Docker.
type Memory struct {
	mu   sync.RWMutex
	exps []Exposure
	mets []Metric
}

func NewMemory() *Memory { return &Memory{} }

func (m *Memory) WriteExposures(_ context.Context, rows []Exposure) error {
	m.mu.Lock()
	m.exps = append(m.exps, rows...)
	m.mu.Unlock()
	return nil
}

func (m *Memory) WriteMetrics(_ context.Context, rows []Metric) error {
	m.mu.Lock()
	m.mets = append(m.mets, rows...)
	m.mu.Unlock()
	return nil
}

// Len returns stored (exposures, metrics) counts.
func (m *Memory) Len() (int, int) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(m.exps), len(m.mets)
}

type firstExp struct {
	variant string
	ts      int64
}

func (m *Memory) firstExposures(exp string) map[string]firstExp {
	first := map[string]firstExp{}
	for _, e := range m.exps {
		if e.Exp != exp {
			continue
		}
		ts := e.TS.UnixNano()
		if f, ok := first[e.Unit]; !ok || ts < f.ts {
			first[e.Unit] = firstExp{variant: e.Variant, ts: ts}
		}
	}
	return first
}

func (m *Memory) VariantCounts(_ context.Context, exp string) (map[string]int, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := map[string]int{}
	for _, f := range m.firstExposures(exp) {
		out[f.variant]++
	}
	return out, nil
}

func (m *Memory) UnitRows(_ context.Context, exp, metric string) ([]UnitRow, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	first := m.firstExposures(exp)
	rows := make(map[string]*UnitRow, len(first))
	for u, f := range first {
		rows[u] = &UnitRow{Unit: u, Variant: f.variant}
	}
	for _, mt := range m.mets {
		if mt.Metric != metric {
			continue
		}
		f, ok := first[mt.Unit]
		if !ok {
			continue
		}
		if mt.TS.UnixNano() >= f.ts {
			rows[mt.Unit].Post += mt.Value
		} else {
			rows[mt.Unit].Pre += mt.Value
		}
	}
	out := make([]UnitRow, 0, len(rows))
	for _, r := range rows {
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Unit < out[j].Unit })
	return out, nil
}
