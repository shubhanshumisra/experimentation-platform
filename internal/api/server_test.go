package api

import (
	"bufio"
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shubhanshumishra/n13-experimentation-platform/internal/admin"
	"github.com/shubhanshumishra/n13-experimentation-platform/internal/assign"
	"github.com/shubhanshumishra/n13-experimentation-platform/internal/auth"
	"github.com/shubhanshumishra/n13-experimentation-platform/internal/pubsub"
)

// OAuth clients, one per role (test values). newServer fetches an access
// token for each from POST /oauth/token; tests name them by these keys.
var testClients = map[string]struct{ id, secret, role string }{
	"t-viewer": {"panel-viewer", "s-viewer", "viewer"},
	"t-editor": {"panel-editor", "s-editor", "editor"},
	"t-admin":  {"panel-admin", "s-admin", "lifecycle_admin"},
}

// testAccess maps "t-viewer" etc. to the access token newServer obtained.
var testAccess = map[string]string{}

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
	pub, priv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	clients := auth.Clients{}
	for _, c := range testClients {
		clients[c.id] = auth.Client{SecretSHA256: auth.HashSecret(c.secret), Role: c.role}
	}
	s := &Server{Client: client, Auth: &auth.Verifier{Key: pub},
		TokenEndpoint: &auth.Issuer{Key: priv, Clients: clients},
		Admin:         &admin.Service{Store: store, Publisher: assign.NewPublisher(nil, bus)}}
	ts := httptest.NewServer(s.Handler())
	t.Cleanup(func() { ts.Close(); client.Close() })
	for name, c := range testClients {
		testAccess[name] = fetchToken(t, ts.URL, c.id, c.secret)
	}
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
// fetchToken runs the client-credentials grant against the test server.
func fetchToken(t *testing.T, base, id, secret string) string {
	t.Helper()
	req, _ := http.NewRequest("POST", base+"/oauth/token", strings.NewReader("grant_type=client_credentials"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(id, secret)
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	var out struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&out); err != nil || r.StatusCode != 200 || out.AccessToken == "" {
		t.Fatalf("token for %s: %d %v", id, r.StatusCode, err)
	}
	return out.AccessToken
}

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
	if a, ok := testAccess[token]; ok {
		token = a
	}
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
		{"editor starts", "POST", "/admin/experiments/home/start", "t-editor", map[string]any{"revision": 1, "reason": "go"}, 200},
		{"editor cannot ramp", "POST", "/admin/experiments/home/arms", "t-editor", map[string]any{"revision": 2, "reason": "x", "arm": "B", "behaviour": "new"}, 403},
		{"editor cannot pause", "POST", "/admin/experiments/home/pause", "t-editor", map[string]any{"revision": 2, "reason": "x"}, 403},
		{"editor cannot kill", "POST", "/admin/experiments/e/kill", "t-editor", map[string]any{"revision": 2, "reason": "x"}, 403},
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
	if len(h.Changes) != 3 || h.Changes[0].Actor != "panel-editor" || h.Changes[1].Actor != "panel-editor" || h.Changes[2].Actor != "panel-admin" ||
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

// sseEvent is one parsed server-sent event.
type sseEvent struct{ id, event, data string }

// openStream opens GET /config/stream on srv with optional Last-Event-ID.
func openStream(t *testing.T, ctx context.Context, url, lastID string) (*http.Response, *bufio.Scanner) {
	t.Helper()
	req, _ := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if lastID != "" {
		req.Header.Set("Last-Event-ID", lastID)
	}
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { r.Body.Close() })
	if r.StatusCode != 200 {
		t.Fatalf("status %d", r.StatusCode)
	}
	return r, bufio.NewScanner(r.Body)
}

// nextFrame reads the next event or comment frame, skipping the retry frame.
func nextFrame(t *testing.T, sc *bufio.Scanner) (ev sseEvent, comment string) {
	t.Helper()
	for sc.Scan() {
		line := sc.Text()
		switch {
		case line == "":
			if ev.event != "" || comment != "" {
				return ev, comment
			}
		case strings.HasPrefix(line, ":"):
			comment = strings.TrimSpace(strings.TrimPrefix(line, ":"))
		case strings.HasPrefix(line, "id: "):
			ev.id = strings.TrimPrefix(line, "id: ")
		case strings.HasPrefix(line, "event: "):
			ev.event = strings.TrimPrefix(line, "event: ")
		case strings.HasPrefix(line, "data: "):
			ev.data = strings.TrimPrefix(line, "data: ")
		}
	}
	t.Fatal("stream ended")
	return
}

// configEvent checks that ev is a config event for version v and returns it.
func configEvent(t *testing.T, ev sseEvent, v int64) assign.Config {
	t.Helper()
	if ev.event != "config" || ev.id != fmt.Sprint(v) {
		t.Fatalf("got %+v, want config event id %d", ev, v)
	}
	var cfg assign.Config
	if err := json.Unmarshal([]byte(ev.data), &cfg); err != nil {
		t.Fatalf("data not a config: %v", err)
	}
	if cfg.Version != v {
		t.Fatalf("data has version %d, id says %d", cfg.Version, v)
	}
	return cfg
}

func TestConfigStreamPushesChanges(t *testing.T) {
	s, ts := newServer(t)
	r, sc := openStream(t, context.Background(), ts.URL+"/config/stream", "")
	if ct := r.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content type %q", ct)
	}
	if cc := r.Header.Get("Cache-Control"); cc != "no-cache" {
		t.Fatalf("cache control %q", cc)
	}
	// A new client gets the current config at once.
	ev, _ := nextFrame(t, sc)
	configEvent(t, ev, 1)

	// An admin change reaches the open stream with the whole new config.
	if code, body := call(t, "POST", ts.URL+"/admin/experiments/e/pause", "t-admin", "", map[string]any{"revision": 2, "reason": "x"}, nil); code != 200 {
		t.Fatal(code, body)
	}
	ev, _ = nextFrame(t, sc)
	cfg := configEvent(t, ev, 2)
	if cfg.Experiments[0].Status != assign.StatusPaused {
		t.Fatalf("pushed config has status %s, want paused", cfg.Experiments[0].Status)
	}
	if s.Client.Config().Version != 2 {
		t.Fatal("instance not at version 2")
	}
}

func TestConfigStreamRetryHasJitter(t *testing.T) {
	_, ts := newServer(t)
	r, err := http.Get(ts.URL + "/config/stream")
	if err != nil {
		t.Fatal(err)
	}
	defer r.Body.Close()
	sc := bufio.NewScanner(r.Body)
	if !sc.Scan() || !strings.HasPrefix(sc.Text(), "retry: ") {
		t.Fatalf("first line %q, want retry", sc.Text())
	}
	ms, err := strconv.Atoi(strings.TrimPrefix(sc.Text(), "retry: "))
	if err != nil || ms < int(RetryBase.Milliseconds()) || ms >= int((RetryBase+RetryJitter).Milliseconds()) {
		t.Fatalf("retry %q outside [base, base+jitter)", sc.Text())
	}
}

func TestConfigStreamResumes(t *testing.T) {
	s, ts := newServer(t)
	s.Heartbeat = 30 * time.Millisecond
	if code, body := call(t, "POST", ts.URL+"/admin/experiments/e/pause", "t-admin", "", map[string]any{"revision": 2, "reason": "x"}, nil); code != 200 {
		t.Fatal(code, body)
	}
	waitClientVersion(t, s, 2)

	// Reconnecting with an older version: the current config comes at once.
	_, sc := openStream(t, context.Background(), ts.URL+"/config/stream", "1")
	ev, _ := nextFrame(t, sc)
	configEvent(t, ev, 2)

	// Up to date (?since works like Last-Event-ID): only heartbeats until a change.
	_, sc2 := openStream(t, context.Background(), ts.URL+"/config/stream?since=2", "")
	if ev, comment := nextFrame(t, sc2); ev.event != "" || comment != "ping" {
		t.Fatalf("up-to-date client got %+v %q, want a heartbeat", ev, comment)
	}
	if code, body := call(t, "POST", ts.URL+"/admin/experiments/e/resume", "t-admin", "", map[string]any{"revision": 3, "reason": "y"}, nil); code != 200 {
		t.Fatal(code, body)
	}
	for {
		ev, _ := nextFrame(t, sc2)
		if ev.event != "" {
			configEvent(t, ev, 3)
			break
		}
	}
}

func TestConfigStreamValidation(t *testing.T) {
	_, ts := newServer(t)
	for _, q := range []string{"?since=abc", "?since=-1", "?since=1.5"} {
		var out map[string]string
		if code := get(t, ts.URL+"/config/stream"+q, &out); code != 400 || out["error"] == "" {
			t.Fatalf("%s: code %d body %v", q, code, out)
		}
	}
}

func TestConfigStreamStopsOnDisconnect(t *testing.T) {
	s, _ := newServer(t)
	done := make(chan struct{})
	h := s.Handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r)
		close(done)
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	r, sc := openStream(t, ctx, srv.URL+"/config/stream", "")
	if ev, _ := nextFrame(t, sc); ev.event != "config" {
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

// The token endpoint is the only way into the admin API: a wrong secret gets
// no token, and a token narrowed to experiments.read cannot start even for a
// client whose role allows it.
func TestOAuthTokenEndpoint(t *testing.T) {
	_, ts := newServer(t)
	req, _ := http.NewRequest("POST", ts.URL+"/oauth/token", strings.NewReader("grant_type=client_credentials"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth("panel-editor", "wrong")
	r, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	r.Body.Close()
	if r.StatusCode != 401 || r.Header.Get("Cache-Control") != "no-store" {
		t.Fatalf("wrong secret: %d %q", r.StatusCode, r.Header.Get("Cache-Control"))
	}

	req, _ = http.NewRequest("POST", ts.URL+"/oauth/token",
		strings.NewReader("grant_type=client_credentials&scope=experiments.read"))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth("panel-editor", "s-editor")
	r, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var tok struct {
		AccessToken string `json:"access_token"`
	}
	json.NewDecoder(r.Body).Decode(&tok)
	r.Body.Close()
	body := map[string]any{"revision": 2, "reason": "x"}
	if code, _ := call(t, "POST", ts.URL+"/admin/experiments/e/pause", tok.AccessToken, "", body, nil); code != 403 {
		t.Fatalf("read-only token paused: %d", code)
	}
	if code, _ := call(t, "GET", ts.URL+"/admin/experiments", tok.AccessToken, "", nil, nil); code != 200 {
		t.Fatalf("read-only token cannot read: %d", code)
	}
	if code, _ := call(t, "GET", ts.URL+"/admin/experiments", "not-a-token", "", nil, nil); code != 401 {
		t.Fatalf("garbage token: %d", code)
	}
}
