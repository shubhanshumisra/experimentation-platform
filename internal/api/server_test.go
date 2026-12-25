package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/shubhanshumishra/n13-experimentation-platform/internal/assign"
	"github.com/shubhanshumishra/n13-experimentation-platform/internal/exposure"
	"github.com/shubhanshumishra/n13-experimentation-platform/internal/pubsub"
)

func newServer(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	cfg := &assign.Config{
		Version: 1,
		Holdout: assign.Holdout{Salt: "uc", Bps: 500},
		Layers:  []assign.Layer{{Name: "l", Salt: "l"}},
		Experiments: []assign.Experiment{{
			Key: "e", Layer: "l", Status: assign.StatusRunning, Salt: "s",
			Ranges:   []assign.Range{{Lo: 0, Hi: 10000}},
			Variants: []assign.Variant{{Name: "control", Weight: 1}, {Name: "A", Weight: 1}},
		}},
	}
	bus := pubsub.NewMemory()
	store := assign.NewMemoryStore(cfg)
	client, err := assign.New(context.Background(), assign.Options{Source: store, Bus: bus, PollInterval: time.Hour})
	if err != nil {
		t.Fatal(err)
	}
	mem := exposure.NewMemory()
	logger := exposure.NewLogger(mem, exposure.LoggerOptions{BatchSize: 10, FlushInterval: 5 * time.Millisecond})
	s := &Server{Client: client, Publisher: assign.NewPublisher(store, bus), Logger: logger, Store: mem}
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(func() { ts.Close(); logger.Close(); client.Close() })
	return s, ts
}

func get(t *testing.T, url string, v any) int {
	t.Helper()
	r, err := http.Get(url)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	if v != nil {
		_ = json.NewDecoder(r.Body).Decode(v)
	}
	return r.StatusCode
}

func send(t *testing.T, method, url string, body any) int {
	t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest(method, url, bytes.NewReader(b))
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	return r.StatusCode
}

func TestAssignAndConfigPush(t *testing.T) {
	s, ts := newServer(t)
	var res assign.Result
	if code := get(t, ts.URL+"/assign?unit=u1", &res); code != 200 {
		t.Fatal(code)
	}
	want := s.Client.Config().Evaluate("u1")
	if fmt.Sprint(res) != fmt.Sprint(want) {
		t.Fatalf("api %+v != lib %+v", res, want)
	}
	if code := get(t, ts.URL+"/assign", nil); code != 400 {
		t.Fatal("missing unit accepted")
	}
	// Publish a config that stops the experiment; the client must see it via push.
	cfg := *s.Client.Config()
	cfg.Version = 0
	cfg.Experiments[0].Status = assign.StatusStopped
	if code := send(t, http.MethodPut, ts.URL+"/config", cfg); code != 200 {
		t.Fatal(code)
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && s.Client.Config().Version != 2 {
		time.Sleep(time.Millisecond)
	}
	var cur assign.Config
	get(t, ts.URL+"/config", &cur)
	if cur.Version != 2 {
		t.Fatalf("config not pushed: version %d", cur.Version)
	}
	if code := get(t, ts.URL+"/assign?unit=u1&exp=e", nil); code != 404 {
		t.Fatalf("stopped experiment still assigns: %d", code)
	}
	bad := cfg
	bad.Experiments[0].Layer = "nope"
	if code := send(t, http.MethodPut, ts.URL+"/config", bad); code != 400 {
		t.Fatal("invalid config accepted")
	}
}

func TestExposureMetricResults(t *testing.T) {
	s, ts := newServer(t)
	for i := 0; i < 400; i++ {
		u := fmt.Sprintf("u%d", i)
		a, ok := s.Client.Config().Assign("e", u)
		if !ok {
			continue
		}
		if code := send(t, http.MethodPost, ts.URL+"/exposure", exposure.Exposure{Unit: u, Exp: "e", Variant: a.Variant}); code != 202 {
			t.Fatal(code)
		}
		if code := send(t, http.MethodPost, ts.URL+"/metric", exposure.Metric{Unit: u, Metric: "m", Value: float64(i % 5)}); code != 202 {
			t.Fatal(code)
		}
	}
	if code := send(t, http.MethodPost, ts.URL+"/exposure", map[string]string{"unit": "x"}); code != 400 {
		t.Fatal("incomplete exposure accepted")
	}
	time.Sleep(30 * time.Millisecond) // let the logger flush
	var out map[string]any
	if code := get(t, ts.URL+"/results/e?metric=m&guardrail=m:1:higher", &out); code != 200 {
		t.Fatalf("results: %d %v", code, out)
	}
	if out["control"] != "control" || out["variants"] == nil {
		t.Fatalf("readout %v", out)
	}
	if code := get(t, ts.URL+"/results/e", nil); code != 400 {
		t.Fatal("missing metric accepted")
	}
	if code := get(t, ts.URL+"/results/e?metric=m&guardrail=bad", nil); code != 400 {
		t.Fatal("bad guardrail accepted")
	}
}

// sseEvent is one parsed server-sent event.
type sseEvent struct{ id, event, data string }

// readEvents parses SSE frames until n events are read or the body ends.
func readEvents(t *testing.T, sc *bufio.Scanner, n int) (events []sseEvent, retry string) {
	t.Helper()
	var cur sseEvent
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "":
			if cur.event != "" {
				events = append(events, cur)
				if len(events) == n {
					return events, retry
				}
			}
			cur = sseEvent{}
		case strings.HasPrefix(line, "retry: "):
			retry = strings.TrimPrefix(line, "retry: ")
		case strings.HasPrefix(line, "id: "):
			cur.id = strings.TrimPrefix(line, "id: ")
		case strings.HasPrefix(line, "event: "):
			cur.event = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			cur.data = strings.TrimPrefix(line, "data: ")
		}
	}
	return events, retry
}

func seedExposures(t *testing.T, s *Server, ts *httptest.Server) {
	t.Helper()
	for i := 0; i < 200; i++ {
		u := fmt.Sprintf("u%d", i)
		a, ok := s.Client.Config().Assign("e", u)
		if !ok {
			continue
		}
		send(t, http.MethodPost, ts.URL+"/exposure", exposure.Exposure{Unit: u, Exp: "e", Variant: a.Variant})
		send(t, http.MethodPost, ts.URL+"/metric", exposure.Metric{Unit: u, Metric: "m", Value: float64(i % 5)})
	}
	time.Sleep(30 * time.Millisecond) // let the logger flush
}

func TestResultsStream(t *testing.T) {
	s, ts := newServer(t)
	seedExposures(t, s, ts)

	r, err := http.Get(ts.URL + "/results/e/stream?metric=m&interval=100ms&max=3")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	if r.StatusCode != 200 {
		t.Fatalf("status %d", r.StatusCode)
	}
	if ct := r.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type %q", ct)
	}
	if cc := r.Header.Get("Cache-Control"); cc != "no-cache" {
		t.Fatalf("cache control %q", cc)
	}
	start := time.Now()
	events, retry := readEvents(t, bufio.NewScanner(r.Body), 10)
	if len(events) != 3 {
		t.Fatalf("max=3 gave %d events", len(events))
	}
	if retry != "100" {
		t.Fatalf("retry %q, want 100", retry)
	}
	for i, ev := range events {
		if ev.id != fmt.Sprint(i+1) || ev.event != "readout" {
			t.Fatalf("event %d = %+v", i, ev)
		}
		var out map[string]any
		if err := json.Unmarshal([]byte(ev.data), &out); err != nil {
			t.Fatalf("event %d data not JSON: %v", i, err)
		}
		if out["experiment"] != "e" || out["control"] != "control" {
			t.Fatalf("event %d readout %v", i, out)
		}
	}
	// Events 2 and 3 wait one interval each.
	if el := time.Since(start); el < 150*time.Millisecond {
		t.Fatalf("3 events in %v: interval not honoured", el)
	}
}

func TestResultsStreamValidation(t *testing.T) {
	_, ts := newServer(t)
	for _, q := range []string{
		"/results/e/stream",                               // no metric
		"/results/e/stream?metric=m&interval=1ms",         // too short
		"/results/e/stream?metric=m&interval=2h",          // too long
		"/results/e/stream?metric=m&interval=soon",        // not a duration
		"/results/e/stream?metric=m&max=0",                // not positive
		"/results/e/stream?metric=m&guardrail=bad",        // bad guardrail
		"/results/missing/stream?metric=m&interval=100ms", // unknown experiment
	} {
		var out map[string]string
		if code := get(t, ts.URL+q, &out); code != 400 || out["error"] == "" {
			t.Fatalf("%s: code %d body %v", q, code, out)
		}
	}
}

func TestResultsStreamStopsOnDisconnect(t *testing.T) {
	s, ts := newServer(t)
	seedExposures(t, s, ts)
	done := make(chan struct{})
	h := s.Handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r)
		close(done)
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+"/results/e/stream?metric=m&interval=100ms", nil)
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	if ev, _ := readEvents(t, bufio.NewScanner(r.Body), 1); len(ev) != 1 {
		t.Fatal("no first event")
	}
	cancel()
	r.Body.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("handler still running after the client disconnected")
	}
}

func TestPutConfigVersionConflict(t *testing.T) {
	s, ts := newServer(t)
	cfg := *s.Client.Config() // version 1
	if code := send(t, http.MethodPut, ts.URL+"/config", &cfg); code != http.StatusConflict {
		t.Fatalf("re-publishing version 1: status %d, want 409", code)
	}
	cfg.Version = 0
	if code := send(t, http.MethodPut, ts.URL+"/config", &cfg); code != 200 {
		t.Fatalf("version 0: status %d, want 200", code)
	}
}

func TestInternalSync(t *testing.T) {
	s, ts := newServer(t)
	cfg := *s.Client.Config()
	cfg.Version = 0
	if code := send(t, http.MethodPut, ts.URL+"/config", &cfg); code != 200 {
		t.Fatal(code)
	}
	deadline := time.Now().Add(time.Second)
	for s.Client.Config().Version != 2 && time.Now().Before(deadline) {
		time.Sleep(2 * time.Millisecond)
	}
	var st assign.Stats
	if code := get(t, ts.URL+"/internal/sync", &st); code != 200 {
		t.Fatal(code)
	}
	if st.ConfigVersion != 2 || st.LastChangeVia != "push" || st.PushRefreshes != 1 || st.MissedPushes != 0 || st.PubSubSuspect {
		t.Fatalf("sync stats = %+v, want version 2 delivered by push", st)
	}
}
