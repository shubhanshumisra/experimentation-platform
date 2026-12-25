package main

import (
	"testing"
	"time"
)

func TestPercentilesNearestRank(t *testing.T) {
	var ds []time.Duration
	for i := 1; i <= 100; i++ {
		ds = append(ds, time.Duration(i)*time.Millisecond)
	}
	p := percentiles(ds)
	if p.P50 != 50 || p.P95 != 95 || p.P99 != 99 || p.Max != 100 {
		t.Fatalf("got %+v", p)
	}
	if one := percentiles([]time.Duration{7 * time.Millisecond}); one.P50 != 7 || one.Max != 7 {
		t.Fatalf("single sample %+v", one)
	}
	if (percentiles(nil) != Percentiles{}) {
		t.Fatal("empty input")
	}
}

func TestSummarizeCountsStatuses(t *testing.T) {
	s := summarize("u", 10, time.Second, 4, 1, time.Second, []sample{
		{200, time.Millisecond}, {200, 3 * time.Millisecond}, {429, 2 * time.Millisecond},
	})
	if s.Status["200"] != 2 || s.Status["429"] != 1 || s.Errors != 1 || s.AchievedRPS != 4 {
		t.Fatalf("%+v", s)
	}
}
