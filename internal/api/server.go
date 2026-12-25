// Package api is the small HTTP surface: assignment, exposure/metric
// ingestion, config publish and experiment results.
package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/shubhanshumishra/n13-experimentation-platform/internal/analysis"
	"github.com/shubhanshumishra/n13-experimentation-platform/internal/assign"
	"github.com/shubhanshumishra/n13-experimentation-platform/internal/exposure"
)

// Server wires the components. Store may be the memory sink or ClickHouse.
type Server struct {
	Client    *assign.Client
	Publisher *assign.Publisher
	Logger    *exposure.Logger
	Store     exposure.Store
}

func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok")) })
	mux.HandleFunc("GET /assign", s.assign)
	mux.HandleFunc("GET /config", s.getConfig)
	mux.HandleFunc("PUT /config", s.putConfig)
	mux.HandleFunc("POST /exposure", s.exposure)
	mux.HandleFunc("POST /metric", s.metric)
	mux.HandleFunc("GET /results/{exp}", s.results)
	mux.HandleFunc("GET /results/{exp}/stream", s.resultsStream)
	// Not published through Apigee (unmatched paths get RF-NotFound there):
	// operators call it on an instance to see how it keeps its config in sync.
	mux.HandleFunc("GET /internal/sync", s.syncStatus)
	return mux
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, code int, err error) {
	writeJSON(w, code, map[string]string{"error": err.Error()})
}

// GET /assign?unit=U            -> every running experiment for U
// GET /assign?unit=U&exp=E      -> just E (404 when not in it)
func (s *Server) assign(w http.ResponseWriter, r *http.Request) {
	unit := r.URL.Query().Get("unit")
	if unit == "" {
		writeJSON(w, 400, map[string]string{"error": "unit is required"})
		return
	}
	if exp := r.URL.Query().Get("exp"); exp != "" {
		a, ok := s.Client.Config().Assign(exp, unit)
		if !ok {
			writeJSON(w, 404, map[string]any{"unit": unit, "experiment": exp, "assigned": false,
				"inHoldout": s.Client.Config().InHoldout(unit)})
			return
		}
		writeJSON(w, 200, a)
		return
	}
	writeJSON(w, 200, s.Client.Evaluate(unit))
}

func (s *Server) getConfig(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, 200, s.Client.Config())
}

// PUT /config publishes a new version (version 0 = auto-increment).
func (s *Server) putConfig(w http.ResponseWriter, r *http.Request) {
	var cfg assign.Config
	if err := json.NewDecoder(r.Body).Decode(&cfg); err != nil {
		writeErr(w, 400, err)
		return
	}
	stored, err := s.Publisher.Publish(r.Context(), &cfg)
	switch {
	case errors.Is(err, assign.ErrVersionConflict):
		writeErr(w, http.StatusConflict, err)
		return
	case err != nil && stored != nil:
		// Stored in the shared store but the announcement failed: every
		// instance still picks it up on its next poll, so report success.
		slog.Warn("config stored but not announced on pub/sub", "version", stored.Version, "err", err)
	case err != nil:
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 200, stored)
}

// GET /internal/sync: this instance's config version and how it got it.
func (s *Server) syncStatus(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, 200, s.Client.Stats())
}

func (s *Server) exposure(w http.ResponseWriter, r *http.Request) {
	var e exposure.Exposure
	if err := json.NewDecoder(r.Body).Decode(&e); err != nil {
		writeErr(w, 400, err)
		return
	}
	if e.Unit == "" || e.Exp == "" || e.Variant == "" {
		writeJSON(w, 400, map[string]string{"error": "unit, exp, variant are required"})
		return
	}
	s.Logger.LogExposure(e)
	w.WriteHeader(http.StatusAccepted)
}

func (s *Server) metric(w http.ResponseWriter, r *http.Request) {
	var m exposure.Metric
	if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
		writeErr(w, 400, err)
		return
	}
	if m.Unit == "" || m.Metric == "" {
		writeJSON(w, 400, map[string]string{"error": "unit and metric are required"})
		return
	}
	s.Logger.LogMetric(m)
	w.WriteHeader(http.StatusAccepted)
}

// parseResultsRequest reads the query shared by /results/{exp} and its stream:
//
//	?metric=M&control=C&alpha=0.05&tau=0.2
//	&guardrail=latency_ms:50:lower  (metric:margin:higher|lower, repeatable)
func parseResultsRequest(r *http.Request) (analysis.Request, error) {
	q := r.URL.Query()
	req := analysis.Request{Experiment: r.PathValue("exp"), Metric: q.Get("metric"), Control: q.Get("control")}
	if req.Metric == "" {
		return req, errors.New("metric is required")
	}
	req.Alpha, _ = strconv.ParseFloat(q.Get("alpha"), 64)
	req.Tau, _ = strconv.ParseFloat(q.Get("tau"), 64)
	for _, g := range q["guardrail"] {
		spec, err := analysis.ParseGuardrail(g)
		if err != nil {
			return req, err
		}
		req.Guardrails = append(req.Guardrails, spec)
	}
	return req, nil
}

func (s *Server) analyze(ctx context.Context, req analysis.Request) (*analysis.Result, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	return analysis.Analyze(ctx, s.Store, s.Client.Config(), req)
}

// GET /results/{exp}?metric=M... (see parseResultsRequest)
func (s *Server) results(w http.ResponseWriter, r *http.Request) {
	req, err := parseResultsRequest(r)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	res, err := s.analyze(r.Context(), req)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	writeJSON(w, 200, res)
}

// Limits for the stream's ?interval= parameter.
const (
	minStreamInterval     = 100 * time.Millisecond
	maxStreamInterval     = time.Minute
	defaultStreamInterval = 2 * time.Second
)

// GET /results/{exp}/stream?metric=M[&interval=2s][&max=N] plus the /results
// query parameters. Server-sent events: one "readout" event per interval with
// the same JSON body as /results, numbered by "id". The request is validated
// and the first readout computed before any header is sent, so a bad request
// still gets a plain 400 JSON error. The stream ends after max events (0 or
// absent = until the client disconnects). A failed readout mid-stream is sent
// as an "error" event and the stream continues.
func (s *Server) resultsStream(w http.ResponseWriter, r *http.Request) {
	req, err := parseResultsRequest(r)
	if err != nil {
		writeErr(w, 400, err)
		return
	}
	q := r.URL.Query()
	interval := defaultStreamInterval
	if v := q.Get("interval"); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil || d < minStreamInterval || d > maxStreamInterval {
			writeJSON(w, 400, map[string]string{"error": "interval must be a duration between 100ms and 1m"})
			return
		}
		interval = d
	}
	max := 0
	if v := q.Get("max"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 {
			writeJSON(w, 400, map[string]string{"error": "max must be a positive integer"})
			return
		}
		max = n
	}
	first, err := s.analyze(r.Context(), req)
	if err != nil {
		writeErr(w, 400, err)
		return
	}

	rc := http.NewResponseController(w)
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no") // ask intermediaries not to buffer
	w.WriteHeader(http.StatusOK)
	if _, err := fmt.Fprintf(w, "retry: %d\n\n", interval.Milliseconds()); err != nil {
		return
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	var res *analysis.Result = first
	for id := 1; ; id++ {
		event, payload := "readout", any(res)
		if res == nil {
			event, payload = "error", map[string]string{"error": err.Error()}
		}
		b, _ := json.Marshal(payload)
		if _, werr := fmt.Fprintf(w, "id: %d\nevent: %s\ndata: %s\n\n", id, event, b); werr != nil {
			return
		}
		if rc.Flush() != nil {
			return
		}
		if max > 0 && id >= max {
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-ticker.C:
		}
		res, err = s.analyze(r.Context(), req)
		if err != nil {
			res = nil
		}
	}
}
