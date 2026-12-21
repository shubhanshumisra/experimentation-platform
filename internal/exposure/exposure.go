// Package exposure is the write side of the analytics pipeline: exposures
// ("unit U saw variant V of experiment E at time T") and metric events are
// buffered in memory and flushed in batches to a Sink (ClickHouse in
// production, memory in tests).
package exposure

import (
	"context"
	"time"
)

// Exposure is one unit being shown one variant. It is logged by the
// application at the moment the variant actually affects what the unit sees,
// not at assignment time: a unit assigned to B that never reached the screen
// where B differs should not dilute B's metric.
type Exposure struct {
	Unit    string    `json:"unit"`
	Exp     string    `json:"exp"`
	Variant string    `json:"variant"`
	Layer   string    `json:"layer"`
	TS      time.Time `json:"ts"`
}

// Metric is one observation of a named metric for a unit. Observations
// before the unit's first exposure form the CUPED pre-period covariate;
// those at or after it are the outcome.
type Metric struct {
	Unit   string    `json:"unit"`
	Metric string    `json:"metric"`
	Value  float64   `json:"value"`
	TS     time.Time `json:"ts"`
}

// Sink receives batches. Implementations must be safe for concurrent use.
type Sink interface {
	WriteExposures(ctx context.Context, rows []Exposure) error
	WriteMetrics(ctx context.Context, rows []Metric) error
}

// UnitRow is what the analysis reads back: per (experiment, unit) the first
// variant seen, the outcome sum after exposure and the covariate sum before.
type UnitRow struct {
	Unit    string
	Variant string
	Post    float64
	Pre     float64
}

// Store is the read side used by analysis.
type Store interface {
	// UnitRows returns one row per unit exposed to exp, with metric sums.
	UnitRows(ctx context.Context, exp, metric string) ([]UnitRow, error)
	// VariantCounts returns exposure unit counts per variant (for SRM).
	VariantCounts(ctx context.Context, exp string) (map[string]int, error)
}
