package api

import (
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"net/http"
	"strconv"
	"time"
)

// Defaults for GET /config/stream.
const (
	// DefaultHeartbeat is how often an idle stream sends a comment line, so
	// proxies and load balancers do not close it for inactivity.
	DefaultHeartbeat = 25 * time.Second
	// Reconnect delay sent as "retry:": RetryBase plus up to RetryJitter,
	// chosen per connection, so that when an instance stops, the clients it
	// held do not all reconnect to the others at the same instant.
	RetryBase   = 2 * time.Second
	RetryJitter = 3 * time.Second
)

// GET /config/stream[?since=V]: server-sent events that push config changes.
//
// This is the last hop of a change: the admin API saves version N+1 in the
// config store and announces it on pub/sub; every instance swaps it in; each
// instance then pushes it to the clients (apps, browsers, services) holding a
// stream to it. Each event carries the whole config, not a "something changed"
// signal, so a client never needs a second request:
//
//	id: <config version>
//	event: config
//	data: <the same JSON as GET /config>
//
// A client that connects with a version older than the current one (?since=V,
// or the Last-Event-ID header a browser's EventSource sends when it reconnects)
// gets the current config at once; a client that is up to date gets nothing
// until the next change; a new client (neither given) gets the current config.
// Only the latest version matters, so versions that came and went while a
// client was away are skipped. Idle streams carry a heartbeat comment. Clients
// should still poll GET /config now and then (with jitter) in case a stream
// silently stalls.
func (s *Server) configStream(w http.ResponseWriter, r *http.Request) {
	since := int64(-1)
	v := r.Header.Get("Last-Event-ID")
	if v == "" {
		v = r.URL.Query().Get("since")
	}
	if v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 0 {
			writeJSON(w, 400, map[string]string{"error": "since (or Last-Event-ID) must be a config version"})
			return
		}
		since = n
	}
	heartbeat := s.Heartbeat
	if heartbeat <= 0 {
		heartbeat = DefaultHeartbeat
	}

	rc := http.NewResponseController(w)
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no") // ask intermediaries not to buffer
	w.WriteHeader(http.StatusOK)
	retry := RetryBase + rand.N(RetryJitter)
	if _, err := fmt.Fprintf(w, "retry: %d\n\n", retry.Milliseconds()); err != nil {
		return
	}
	if rc.Flush() != nil {
		return
	}

	hb := time.NewTicker(heartbeat)
	defer hb.Stop()
	for {
		// Take the channel before reading the config: a swap between the two
		// steps then closes this channel, so it is never missed.
		changed := s.Client.Changed()
		cfg := s.Client.Config()
		if cfg.Version > since {
			b, err := json.Marshal(cfg)
			if err != nil {
				return
			}
			if _, err := fmt.Fprintf(w, "id: %d\nevent: config\ndata: %s\n\n", cfg.Version, b); err != nil {
				return
			}
			if rc.Flush() != nil {
				return
			}
			since = cfg.Version
		}
		select {
		case <-r.Context().Done():
			return
		case <-changed:
		case <-hb.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			if rc.Flush() != nil {
				return
			}
		}
	}
}
