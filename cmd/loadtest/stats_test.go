package main

import (
	"testing"
	"time"
)

func TestSummarisePercentiles(t *testing.T) {
	var samples []Sample
	for ms := 100; ms >= 1; ms-- {
		samples = append(samples, Sample{Kind: "pin_ok", Route: "verify", Status: 200, Dur: time.Duration(ms) * time.Millisecond, Expected: true})
	}
	samples = append(samples, Sample{Kind: "pin_ok", Route: "begin", Status: 503, Dur: time.Millisecond})

	got := Summarise(samples, nil)
	if len(got) != 2 {
		t.Fatalf("got %d summaries, want 2: %+v", len(got), got)
	}
	begin, verify := got[0], got[1]
	if begin.Route != "begin" || verify.Route != "verify" {
		t.Fatalf("order = %s, %s; want begin, verify", begin.Route, verify.Route)
	}
	if verify.Count != 100 || verify.P50 != 50 || verify.P95 != 95 || verify.P99 != 99 || verify.Max != 100 {
		t.Errorf("verify = %+v, want count 100, p50 50, p95 95, p99 99, max 100", verify)
	}
	if verify.Unexpected != 0 || verify.Status5xx != 0 {
		t.Errorf("verify = %+v, want no unexpected and no 5xx", verify)
	}
	if begin.Status5xx != 1 || begin.Unexpected != 1 {
		t.Errorf("begin = %+v, want one 5xx and one unexpected", begin)
	}
}
