package exposure

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/ClickHouse/clickhouse-go/v2"
	"github.com/ClickHouse/clickhouse-go/v2/lib/driver"
)

// ClickHouse is a Sink and a Store over two MergeTree tables.
//
// exposures is ordered by (exp, unit, ts): the analysis groups by unit inside
// one experiment, so that is the read pattern; argMin(variant, ts) picks the
// first exposure if a unit was (wrongly) logged twice with different arms.
// metrics is ordered by (metric, unit, ts) for the same reason.
type ClickHouse struct {
	conn driver.Conn
	db   string
}

// OpenClickHouse connects over the native protocol (user default, password
// from $CLICKHOUSE_PASSWORD) and creates the schema.
func OpenClickHouse(ctx context.Context, addr, db string) (*ClickHouse, error) {
	conn, err := clickhouse.Open(&clickhouse.Options{
		Addr:        []string{addr},
		Auth:        clickhouse.Auth{Database: "default", Username: "default", Password: os.Getenv("CLICKHOUSE_PASSWORD")},
		Settings:    clickhouse.Settings{"max_execution_time": 60},
		DialTimeout: 5 * time.Second,
		Compression: &clickhouse.Compression{Method: clickhouse.CompressionLZ4},
	})
	if err != nil {
		return nil, err
	}
	if err := conn.Ping(ctx); err != nil {
		return nil, fmt.Errorf("clickhouse ping %s: %w", addr, err)
	}
	c := &ClickHouse{conn: conn, db: db}
	if err := c.migrate(ctx); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *ClickHouse) migrate(ctx context.Context) error {
	stmts := []string{
		fmt.Sprintf(`CREATE DATABASE IF NOT EXISTS %s`, c.db),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s.exposures (
			unit    String,
			exp     LowCardinality(String),
			variant LowCardinality(String),
			layer   LowCardinality(String),
			ts      DateTime64(3)
		) ENGINE = MergeTree ORDER BY (exp, unit, ts)`, c.db),
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s.metrics (
			unit   String,
			metric LowCardinality(String),
			value  Float64,
			ts     DateTime64(3)
		) ENGINE = MergeTree ORDER BY (metric, unit, ts)`, c.db),
	}
	for _, s := range stmts {
		if err := c.conn.Exec(ctx, s); err != nil {
			return fmt.Errorf("migrate: %w", err)
		}
	}
	return nil
}

// Truncate empties both tables (used by the demo/integration path).
func (c *ClickHouse) Truncate(ctx context.Context) error {
	for _, t := range []string{"exposures", "metrics"} {
		if err := c.conn.Exec(ctx, fmt.Sprintf("TRUNCATE TABLE %s.%s", c.db, t)); err != nil {
			return err
		}
	}
	return nil
}

func (c *ClickHouse) Close() error { return c.conn.Close() }

func (c *ClickHouse) WriteExposures(ctx context.Context, rows []Exposure) error {
	b, err := c.conn.PrepareBatch(ctx, fmt.Sprintf("INSERT INTO %s.exposures", c.db))
	if err != nil {
		return err
	}
	for _, r := range rows {
		if err := b.Append(r.Unit, r.Exp, r.Variant, r.Layer, r.TS); err != nil {
			return err
		}
	}
	return b.Send()
}

func (c *ClickHouse) WriteMetrics(ctx context.Context, rows []Metric) error {
	b, err := c.conn.PrepareBatch(ctx, fmt.Sprintf("INSERT INTO %s.metrics", c.db))
	if err != nil {
		return err
	}
	for _, r := range rows {
		if err := b.Append(r.Unit, r.Metric, r.Value, r.TS); err != nil {
			return err
		}
	}
	return b.Send()
}

func (c *ClickHouse) VariantCounts(ctx context.Context, exp string) (map[string]int, error) {
	q := fmt.Sprintf(`SELECT variant, count() FROM (
		SELECT unit, argMin(variant, ts) AS variant FROM %s.exposures WHERE exp = ? GROUP BY unit
	) GROUP BY variant`, c.db)
	rows, err := c.conn.Query(ctx, q, exp)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var v string
		var n uint64
		if err := rows.Scan(&v, &n); err != nil {
			return nil, err
		}
		out[v] = int(n)
	}
	return out, rows.Err()
}

func (c *ClickHouse) UnitRows(ctx context.Context, exp, metric string) ([]UnitRow, error) {
	q := fmt.Sprintf(`
		WITH first AS (
			SELECT unit, argMin(variant, ts) AS variant, min(ts) AS t0
			FROM %[1]s.exposures WHERE exp = ? GROUP BY unit
		)
		SELECT f.unit, f.variant,
		       sumIf(m.value, m.ts >= f.t0) AS post,
		       sumIf(m.value, m.ts <  f.t0) AS pre
		FROM first f
		LEFT JOIN %[1]s.metrics m ON m.unit = f.unit AND m.metric = ?
		GROUP BY f.unit, f.variant
		ORDER BY f.unit`, c.db)
	rows, err := c.conn.Query(ctx, q, exp, metric)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []UnitRow
	for rows.Next() {
		var r UnitRow
		if err := rows.Scan(&r.Unit, &r.Variant, &r.Post, &r.Pre); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}
