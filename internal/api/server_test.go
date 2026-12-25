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

	"github.com/shubhanshumishra/n13-experimentation-platform/internal/admin"
	"github.com/shubhanshumishra/n13-experimentation-platform/internal/assign"
	"github.com/shubhanshumishra/n13-experimentation-platform/internal/auth"
	"github.com/shubhanshumishra/n13-experimentation-platform/internal/exposure"
	"github.com/shubhanshumishra/n13-experimentation-platform/internal/pubsub"
)

// Local bearer tokens, one per role (test values).
var testTokens = auth.Tokens{
	"t-viewer": {Client: "panel-viewer", Role: "viewer"},
	"t-editor": {Client: "panel-editor", Role: "editor"},
	"t-admin":  {Client: "panel-admin", Role: "lifecycle_admin"},
}

func newServer(t *testing.T) (*Server, *httptest.Server) {
	t.Helper()
	cfg := &assign.Config{
		Version: 1,
		Holdout: assign.Holdout{Salt: "uc", Bps: 500},
		Layers:  []assign.Layer{{Name: "l", Salt: "l"}},
		Experiments: []assign.Experiment{{
			Key: "e", Layer: "l", Status: assign.StatusRunning, Salt: "s", Arms: 2,
			Serve: map[string]string{"control": "old", "A": "new"}, Baseline: "old", Revision: 2,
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
	s := &Server{Client: client, Logger: logger, Store: mem, Auth: testTokens,
		Admin: &admin.Service{Store: store, Publisher: assign.NewPublisher(nil, bus)}}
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
	code, _ := call(t, method, url, "", "", body, nil)
	return code
}

// call sends an authenticated request; out receives the JSON response.
func call(t *testing.T, method, url, token, idemKey string, body, out any) (int, string) {
	t.Helper()
	var rd *bytes.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	} else {
		rd = bytes.NewReader(nil)
	}
	req, _ := http.NewRequest(method, url, rd)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if idemKey != "" {
		req.Header.Set("Idempotency-Key", idemKey)
	}
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	var buf bytes.Buffer
	buf.ReadFrom(r.Body)
	if out != nil {
		_ = json.Unmarshal(buf.Bytes(), out)
	}
	return r.StatusCode, buf.String()
}

func waitClientVersion(t *testing.T, s *Server, v int64) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && s.Client.Config().Version < v {
		time.Sleep(time.Millisecond)
	}
	if got := s.Client.Config().Version; got < v {
		t.Fatalf("client at version %d, want %d", got, v)
	}
}

func TestAssignAndAdminPush(t *testing.T) {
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
	// Kill through the admin API; serving instances see it through the push.
	var out admin.Outcome
	code, body := call(t, "POST", ts.URL+"/admin/experiments/e/kill", "t-admin", "", map[string]any{"revision": 2, "reason": "bug in new"}, &out)
	if code != 200 || out.Experiment.Status != assign.StatusKilled || out.ConfigVersion != 2 {
		t.Fatalf("kill: %d %s", code, body)
	}
	waitClientVersion(t, s, 2)
	for i := 0; i < 200; i++ {
		var a assign.Assignment
		if code := get(t, ts.URL+fmt.Sprintf("/assign?unit=u%d&exp=e", i), &a); code != 200 || a.Behaviour != "old" || a.Tracked {
			t.Fatalf("after kill: %d %+v", code, a)
		}
	}
	var cur assign.Config
	get(t, ts.URL+"/config", &cur)
	if cur.Version != 2 {
		t.Fatalf("GET /config version %d", cur.Version)
	}
	if code := send(t, http.MethodPut, ts.URL+"/config", cur); code != http.StatusMethodNotAllowed {
		t.Fatalf("raw config writes must be gone: %d", code)
	}
}

// Each role can do exactly what its scopes allow.
func TestAdminRBAC(t *testing.T) {
	_, ts := newServer(t)
	reg := map[string]any{"key": "home", "layer": "l", "arms": 4, "reason": "new home screen",
		"serve": map[string]string{"control": "old", "A": "new", "B": "old", "C": "old"}}
	cases := []struct {
		name, method, path, token string
		body                      any
		want                      int
	}{
		{"no token", "GET", "/admin/experiments", "", nil, 401},
		{"bad token", "GET", "/admin/experiments", "nope", nil, 401},
		{"viewer reads", "GET", "/admin/experiments", "t-viewer", nil, 200},
		{"viewer cannot register", "POST", "/admin/experiments", "t-viewer", reg, 403},
		{"editor registers", "POST", "/admin/experiments", "t-editor", reg, 201},
		{"editor cannot start", "POST", "/admin/experiments/home/start", "t-editor", map[string]any{"revision": 1, "reason": "go"}, 403},
		{"editor cannot kill", "POST", "/admin/experiments/e/kill", "t-editor", map[string]any{"revision": 2, "reason": "x"}, 403},
		{"admin starts", "POST", "/admin/experiments/home/start", "t-admin", map[string]any{"revision": 1, "reason": "go"}, 200},
		{"admin ramps", "POST", "/admin/experiments/home/arms", "t-admin", map[string]any{"revision": 2, "reason": "no crashes", "arm": "B", "behaviour": "new"}, 200},
		{"viewer reads history", "GET", "/admin/experiments/home/history", "t-viewer", nil, 200},
	}
	for _, c := range cases {
		var out map[string]any
		code, body := call(t, c.method, ts.URL+c.path, c.token, "", c.body, &out)
		if code != c.want {
			t.Fatalf("%s: %d, want %d (%s)", c.name, code, c.want, body)
		}
		if code == 403 && !strings.Contains(body, "missing scope experiments.") {
			t.Fatalf("%s: 403 should name the scope: %s", c.name, body)
		}
	}
	var h struct{ Changes []assign.Change }
	call(t, "GET", ts.URL+"/admin/experiments/home/history", "t-viewer", "", nil, &h)
	if len(h.Changes) != 3 || h.Changes[0].Actor != "panel-editor" || h.Changes[2].Actor != "panel-admin" ||
		h.Changes[2].After.Serve["B"] != "new" || h.Changes[2].Before.Serve["B"] != "old" {
		t.Fatalf("history %+v", h.Changes)
	}
}

func TestAdminErrorsAndIdempotency(t *testing.T) {
	_, ts := newServer(t)
	post := func(path, key string, body any) (int, string) {
		return call(t, "POST", ts.URL+path, "t-admin", key, body, nil)
	}
	checks := []struct {
		name string
		code int
		got  func() (int, string)
	}{
		{"no reason", 400, func() (int, string) { return post("/admin/experiments/e/pause", "", map[string]any{"revision": 2}) }},
		{"stale revision", 409, func() (int, string) {
			return post("/admin/experiments/e/pause", "", map[string]any{"revision": 1, "reason": "x"})
		}},
		{"bad transition", 409, func() (int, string) {
			return post("/admin/experiments/e/resume", "", map[string]any{"revision": 2, "reason": "x"})
		}},
		{"untested winner", 400, func() (int, string) {
			return post("/admin/experiments/e/scale", "", map[string]any{"revision": 2, "reason": "x", "winner": "other"})
		}},
		{"unknown experiment", 404, func() (int, string) {
			return post("/admin/experiments/zzz/pause", "", map[string]any{"revision": 1, "reason": "x"})
		}},
		{"change control", 400, func() (int, string) {
			return post("/admin/experiments/e/arms", "", map[string]any{"revision": 2, "reason": "x", "arm": "control", "behaviour": "new"})
		}},
	}
	for _, c := range checks {
		if code, body := c.got(); code != c.code {
			t.Fatalf("%s: %d, want %d (%s)", c.name, code, c.code, body)
		}
	}
	var stale map[string]any
	call(t, "POST", ts.URL+"/admin/experiments/e/pause", "t-admin", "", map[string]any{"revision": 1, "reason": "x"}, &stale)
	if stale["currentRevision"] != float64(2) {
		t.Fatalf("409 should give the current revision: %v", stale)
	}
	// Double click: the same key twice applies once.
	body := map[string]any{"revision": 2, "reason": "investigating"}
	var a, b admin.Outcome
	call(t, "POST", ts.URL+"/admin/experiments/e/pause", "t-admin", "k1", body, &a)
	code, raw := call(t, "POST", ts.URL+"/admin/experiments/e/pause", "t-admin", "k1", body, &b)
	if code != 200 || a.Replayed || !b.Replayed || a.ConfigVersion != b.ConfigVersion {
		t.Fatalf("replay: %d %s", code, raw)
	}
	if code, raw := post("/admin/experiments/e/kill", "k1", map[string]any{"revision": 3, "reason": "x"}); code != 422 {
		t.Fatalf("reused key: %d %s", code, raw)
	}
}

func TestServingOnlyInstanceHasNoAdminAPI(t *testing.T) {
	s, _ := newServer(t)
	s.Admin = nil
	ts := httptest.NewServer(s.Handler())
	defer ts.Close()
	if code := get(t, ts.URL+"/admin/experiments", nil); code != 404 {
		t.Fatalf("admin route on a serving-only instance: %d", code)
	}
}

func TestExposureMetricResults(t *testing.T) {
	s, ts := newServer(t)
	seedExposures(t, s, ts, 400)
	if code := send(t, http.MethodPost, ts.URL+"/exposure", map[string]string{"unit": "x"}); code != 400 {
		t.Fatal("incomplete exposure accepted")
	}
	var out map[string]any
	if code := get(t, ts.URL+"/results/e?metric=m&plannedN=100&guardrail=m:1:higher", &out); code != 200 {
		t.Fatalf("results: %d %v", code, out)
	}
	arms, _ := out["arms"].([]any)
	if len(arms) != 1 || out["final"] != true || out["controlN"] == nil {
		t.Fatalf("readout %v", out)
	}
	if arm := arms[0].(map[string]any); arm["arm"] != "A" || arm["behaviour"] != "new" || arm["cupedWelch"] == nil {
		t.Fatalf("arm readout %v", arm)
	}
	for _, q := range []string{"/results/e", "/results/e?metric=m&guardrail=bad", "/results/e?metric=m&plannedN=x"} {
		if code := get(t, ts.URL+q, nil); code != 400 {
			t.Fatalf("%s accepted", q)
		}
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

func seedExposures(t *testing.T, s *Server, ts *httptest.Server, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		u := fmt.Sprintf("u%d", i)
		a, ok := s.Client.Config().Assign("e", u)
		if !ok || !a.Tracked {
			continue
		}
		if code := send(t, http.MethodPost, ts.URL+"/exposure", exposure.Exposure{Unit: u, Exp: "e", Variant: a.Arm}); code != 202 {
			t.Fatal(code)
		}
		if code := send(t, http.MethodPost, ts.URL+"/metric", exposure.Metric{Unit: u, Metric: "m", Value: float64(i % 5)}); code != 202 {
			t.Fatal(code)
		}
	}
	time.Sleep(30 * time.Millisecond) // let the logger flush
}

func TestResultsStream(t *testing.T) {
	s, ts := newServer(t)
	seedExposures(t, s, ts, 200)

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
		if out["experiment"] != "e" || out["controlN"] == nil {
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
	seedExposures(t, s, ts, 200)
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

func TestInternalSync(t *testing.T) {
	s, ts := newServer(t)
	if code, body := call(t, "POST", ts.URL+"/admin/experiments/e/pause", "t-admin", "", map[string]any{"revision": 2, "reason": "x"}, nil); code != 200 {
		t.Fatal(code, body)
	}
	waitClientVersion(t, s, 2)
	var st assign.Stats
	if code := get(t, ts.URL+"/internal/sync", &st); code != 200 {
		t.Fatal(code)
	}
	if st.ConfigVersion != 2 || st.LastChangeVia != "push" || st.PushRefreshes != 1 || st.MissedPushes != 0 || st.PubSubSuspect {
		t.Fatalf("sync stats = %+v, want version 2 delivered by push", st)
	}
}
