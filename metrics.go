package main

import (
	"cmp"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"sync"
	"time"
)

// metrics are the gateway's counters, in Prometheus' text format. Their
// labels come from the config and the tool list, never from a request.
type metrics struct {
	mu           sync.Mutex
	calls        map[callLabels]callStats
	authFailures int
	reloads      map[bool]int // by success
}

type callLabels struct{ tenant, tool, outcome string }

type callStats struct {
	n   int
	dur time.Duration
}

func newMetrics() *metrics {
	return &metrics{calls: map[callLabels]callStats{}, reloads: map[bool]int{}}
}

func (m *metrics) call(tenant, tool, outcome string, d time.Duration) {
	m.mu.Lock()
	defer m.mu.Unlock()
	l := callLabels{tenant, tool, outcome}
	s := m.calls[l]
	m.calls[l] = callStats{s.n + 1, s.dur + d}
}

func (m *metrics) authFailure() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.authFailures++
}

func (m *metrics) reload(ok bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reloads[ok]++
}

func (m *metrics) ServeHTTP(w http.ResponseWriter, _ *http.Request) {
	m.mu.Lock()
	calls, authFailures, good, bad := maps.Clone(m.calls), m.authFailures, m.reloads[true], m.reloads[false]
	m.mu.Unlock()

	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	p := func(format string, args ...any) { _, _ = fmt.Fprintf(w, format, args...) }
	p("# HELP plugit_gateway_call_duration_seconds Tool calls and their total time, by outcome.\n")
	p("# TYPE plugit_gateway_call_duration_seconds summary\n")
	keys := slices.SortedFunc(maps.Keys(calls), func(a, b callLabels) int {
		return cmp.Or(cmp.Compare(a.tenant, b.tenant), cmp.Compare(a.tool, b.tool), cmp.Compare(a.outcome, b.outcome))
	})
	for _, l := range keys {
		labels := fmt.Sprintf("{tenant=%q,tool=%q,outcome=%q}", l.tenant, l.tool, l.outcome)
		p("plugit_gateway_call_duration_seconds_sum%s %g\n", labels, calls[l].dur.Seconds())
		p("plugit_gateway_call_duration_seconds_count%s %d\n", labels, calls[l].n)
	}
	p("# HELP plugit_gateway_auth_failures_total Requests refused for a missing or unknown API key.\n")
	p("# TYPE plugit_gateway_auth_failures_total counter\nplugit_gateway_auth_failures_total %d\n", authFailures)
	p("# HELP plugit_gateway_reloads_total Config reloads, by result.\n")
	p("# TYPE plugit_gateway_reloads_total counter\n")
	p("plugit_gateway_reloads_total{result=\"ok\"} %d\nplugit_gateway_reloads_total{result=\"error\"} %d\n", good, bad)
}
