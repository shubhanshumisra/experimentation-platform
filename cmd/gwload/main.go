// gwload is a small open-loop load generator for the gateway: it sends GET
// requests at a fixed rate, records status codes and latencies, and prints
// (and optionally writes as JSON) the status mix and latency percentiles.
// It is used to show the gateway's spike arrest and quota at work: past the
// product's limits the extra requests come back as 429 instead of reaching
// the backend.
//
//	gwload -url https://HOST/v1/exp/assign?unit=u1 -key KEY -rps 20 -duration 30s
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"sort"
	"sync"
	"time"
)

// Summary is the run's outcome.
type Summary struct {
	URL         string         `json:"url"`
	TargetRPS   float64        `json:"targetRps"`
	Duration    string         `json:"duration"`
	Sent        int            `json:"sent"`
	Errors      int            `json:"errors"` // transport errors (no HTTP status)
	Status      map[string]int `json:"status"`
	AchievedRPS float64        `json:"achievedRps"`
	// Latency percentiles in milliseconds, per status code.
	LatencyMs map[string]Percentiles `json:"latencyMs"`
}

// Percentiles of one status code's latencies.
type Percentiles struct {
	P50 float64 `json:"p50"`
	P95 float64 `json:"p95"`
	P99 float64 `json:"p99"`
	Max float64 `json:"max"`
}

type sample struct {
	code int
	d    time.Duration
}

func main() {
	url := flag.String("url", "", "URL to GET (required)")
	key := flag.String("key", "", "API key sent as x-api-key")
	rps := flag.Float64("rps", 10, "requests per second (open loop)")
	dur := flag.Duration("duration", 20*time.Second, "how long to send")
	out := flag.String("out", "", "write the summary JSON here")
	timeout := flag.Duration("timeout", 10*time.Second, "per-request timeout")
	flag.Parse()
	if *url == "" || *rps <= 0 {
		flag.Usage()
		os.Exit(2)
	}

	client := &http.Client{Timeout: *timeout, Transport: &http.Transport{MaxIdleConnsPerHost: 256}}
	var (
		mu      sync.Mutex
		samples []sample
		errs    int
		wg      sync.WaitGroup
	)
	fire := func() {
		defer wg.Done()
		req, _ := http.NewRequest(http.MethodGet, *url, nil)
		if *key != "" {
			req.Header.Set("x-api-key", *key)
		}
		start := time.Now()
		resp, err := client.Do(req)
		if err != nil {
			mu.Lock()
			errs++
			mu.Unlock()
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		resp.Body.Close()
		d := time.Since(start)
		mu.Lock()
		samples = append(samples, sample{resp.StatusCode, d})
		mu.Unlock()
	}

	// Open loop: a request starts every 1/rps regardless of how slow earlier
	// ones are, so a slow backend cannot hide behind a lower offered load.
	interval := time.Duration(float64(time.Second) / *rps)
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	start := time.Now()
	deadline := start.Add(*dur)
	sent := 0
	for now := range ticker.C {
		if now.After(deadline) {
			break
		}
		wg.Add(1)
		sent++
		go fire()
	}
	elapsed := time.Since(start)
	wg.Wait()

	s := summarize(*url, *rps, *dur, sent, errs, elapsed, samples)
	b, _ := json.MarshalIndent(s, "", "  ")
	fmt.Println(string(b))
	if *out != "" {
		if err := os.WriteFile(*out, append(b, '\n'), 0o644); err != nil {
			fmt.Fprintln(os.Stderr, "write:", err)
			os.Exit(1)
		}
	}
}

func summarize(url string, rps float64, dur time.Duration, sent, errs int, elapsed time.Duration, samples []sample) Summary {
	s := Summary{URL: url, TargetRPS: rps, Duration: dur.String(), Sent: sent, Errors: errs,
		Status: map[string]int{}, LatencyMs: map[string]Percentiles{}}
	if elapsed > 0 {
		s.AchievedRPS = float64(sent) / elapsed.Seconds()
	}
	byCode := map[string][]time.Duration{}
	for _, x := range samples {
		c := fmt.Sprint(x.code)
		s.Status[c]++
		byCode[c] = append(byCode[c], x.d)
	}
	for c, ds := range byCode {
		s.LatencyMs[c] = percentiles(ds)
	}
	return s
}

// percentiles uses the nearest-rank method on a sorted copy.
func percentiles(ds []time.Duration) Percentiles {
	if len(ds) == 0 {
		return Percentiles{}
	}
	sorted := append([]time.Duration(nil), ds...)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i] < sorted[j] })
	at := func(p float64) float64 {
		i := int(p*float64(len(sorted))+0.999999) - 1
		if i < 0 {
			i = 0
		}
		if i >= len(sorted) {
			i = len(sorted) - 1
		}
		return float64(sorted[i].Microseconds()) / 1000
	}
	return Percentiles{P50: at(0.50), P95: at(0.95), P99: at(0.99), Max: at(1)}
}
