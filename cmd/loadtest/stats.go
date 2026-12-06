package main

import (
	"cmp"
	"slices"
	"time"
)

// Sample is one timed request: a route of one verification kind.
type Sample struct {
	Kind, Route string
	Status      int // 0 for a transport error
	Dur         time.Duration
	Expected    bool
}

// Summary is one kind and route over one rate. Durations are in ms.
// Status4xx counts 4xx answers other than 429, so the 4xx, 429 and 5xx
// columns never count a response twice. Unexpected counts every answer that
// is not the route's expected status, including transport errors.
type Summary struct {
	Kind       string `json:"kind"`
	Route      string `json:"route"`
	Count      int64  `json:"count"`
	P50        int64  `json:"p50"`
	P95        int64  `json:"p95"`
	P99        int64  `json:"p99"`
	Max        int64  `json:"max"`
	Status4xx  int    `json:"status4xx"`
	Status429  int    `json:"status429"`
	Status5xx  int    `json:"status5xx"`
	Unexpected int    `json:"unexpected"`
	Dropped    int    `json:"dropped"`
}

// droppedRoute is the row a dropped start of kind is reported on: the route
// it would have called first.
func droppedRoute(kind string) string {
	if kind == kindFactors {
		return routeFactors
	}
	return routeBegin
}

// Summarise groups samples by kind and route, with nearest-rank percentiles.
// dropped counts starts per kind that found no free subject; they appear on
// the kind's first route, with a row of their own if it has no samples.
func Summarise(samples []Sample, dropped map[string]int) []Summary {
	type key struct{ kind, route string }
	durs := map[key][]int64{}
	rows := map[key]*Summary{}
	row := func(k key) *Summary {
		if rows[k] == nil {
			rows[k] = &Summary{Kind: k.kind, Route: k.route}
		}
		return rows[k]
	}
	for _, s := range samples {
		k := key{s.Kind, s.Route}
		r := row(k)
		durs[k] = append(durs[k], s.Dur.Milliseconds())
		switch {
		case s.Status == 429:
			r.Status429++
		case s.Status >= 400 && s.Status < 500:
			r.Status4xx++
		case s.Status >= 500:
			r.Status5xx++
		}
		if !s.Expected {
			r.Unexpected++
		}
	}
	for kind, n := range dropped {
		row(key{kind, droppedRoute(kind)}).Dropped += n
	}

	out := make([]Summary, 0, len(rows))
	for k, r := range rows {
		d := durs[k]
		slices.Sort(d)
		r.Count = int64(len(d))
		r.P50, r.P95, r.P99 = nearestRank(d, 50), nearestRank(d, 95), nearestRank(d, 99)
		if len(d) > 0 {
			r.Max = d[len(d)-1]
		}
		out = append(out, *r)
	}
	slices.SortFunc(out, func(a, b Summary) int {
		return cmp.Or(cmp.Compare(a.Kind, b.Kind), cmp.Compare(a.Route, b.Route))
	})
	return out
}

// nearestRank returns the p-th percentile of sorted: the smallest value with
// at least p% of the values at or below it. Zero for no values.
func nearestRank(sorted []int64, p int) int64 {
	if len(sorted) == 0 {
		return 0
	}
	rank := (p*len(sorted) + 99) / 100 // ceil(p/100 * n)
	return sorted[max(rank, 1)-1]
}
