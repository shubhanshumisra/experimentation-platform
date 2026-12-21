package exposure

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"
)

// Logger batches exposures and metrics and writes them asynchronously.
// Back-pressure policy: the inbound channel is bounded; when it is full the
// event is dropped and counted (Dropped). Losing an exposure is better than
// blocking a request path, and the SRM check will surface systematic loss.
type Logger struct {
	sink      Sink
	batch     int
	interval  time.Duration
	expCh     chan Exposure
	metCh     chan Metric
	stop      chan struct{}
	wg        sync.WaitGroup
	log       *slog.Logger
	Dropped   atomic.Int64
	Flushed   atomic.Int64 // rows written
	FlushErrs atomic.Int64
}

type LoggerOptions struct {
	BatchSize     int
	FlushInterval time.Duration
	QueueSize     int
	Logger        *slog.Logger
}

func NewLogger(sink Sink, o LoggerOptions) *Logger {
	if o.BatchSize <= 0 {
		o.BatchSize = 1000
	}
	if o.FlushInterval <= 0 {
		o.FlushInterval = 500 * time.Millisecond
	}
	if o.QueueSize <= 0 {
		o.QueueSize = 100_000
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	l := &Logger{
		sink: sink, batch: o.BatchSize, interval: o.FlushInterval,
		expCh: make(chan Exposure, o.QueueSize), metCh: make(chan Metric, o.QueueSize),
		stop: make(chan struct{}), log: o.Logger,
	}
	l.wg.Add(1)
	go l.run()
	return l
}

// LogExposure enqueues; never blocks.
func (l *Logger) LogExposure(e Exposure) {
	if e.TS.IsZero() {
		e.TS = time.Now()
	}
	select {
	case l.expCh <- e:
	default:
		l.Dropped.Add(1)
	}
}

// LogMetric enqueues; never blocks.
func (l *Logger) LogMetric(m Metric) {
	if m.TS.IsZero() {
		m.TS = time.Now()
	}
	select {
	case l.metCh <- m:
	default:
		l.Dropped.Add(1)
	}
}

// Close flushes everything queued and stops the worker.
func (l *Logger) Close() {
	close(l.stop)
	l.wg.Wait()
}

func (l *Logger) run() {
	defer l.wg.Done()
	t := time.NewTicker(l.interval)
	defer t.Stop()
	exps := make([]Exposure, 0, l.batch)
	mets := make([]Metric, 0, l.batch)
	flush := func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if len(exps) > 0 {
			if err := l.sink.WriteExposures(ctx, exps); err != nil {
				l.FlushErrs.Add(1)
				l.log.Warn("exposure: flush exposures failed", "n", len(exps), "err", err)
			} else {
				l.Flushed.Add(int64(len(exps)))
			}
			exps = exps[:0]
		}
		if len(mets) > 0 {
			if err := l.sink.WriteMetrics(ctx, mets); err != nil {
				l.FlushErrs.Add(1)
				l.log.Warn("exposure: flush metrics failed", "n", len(mets), "err", err)
			} else {
				l.Flushed.Add(int64(len(mets)))
			}
			mets = mets[:0]
		}
	}
	for {
		select {
		case e := <-l.expCh:
			exps = append(exps, e)
			if len(exps) >= l.batch {
				flush()
			}
		case m := <-l.metCh:
			mets = append(mets, m)
			if len(mets) >= l.batch {
				flush()
			}
		case <-t.C:
			flush()
		case <-l.stop:
			// drain what is still queued
			for {
				select {
				case e := <-l.expCh:
					exps = append(exps, e)
				case m := <-l.metCh:
					mets = append(mets, m)
				default:
					flush()
					return
				}
			}
		}
	}
}
