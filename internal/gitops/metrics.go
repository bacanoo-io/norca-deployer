// SPDX-FileCopyrightText: 2026 Norca contributors
// SPDX-License-Identifier: Apache-2.0

package gitops

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// metricPrefix starts the name of every metric of the daemon.
const metricPrefix = "norca_deployer_gitops_"

// runDurationBuckets are the upper bounds, in seconds, of the histogram of
// run durations: a plan takes seconds, an apply with health checks minutes.
var runDurationBuckets = []float64{1, 5, 15, 30, 60, 120, 300, 600, 1800, 3600}

// Metrics are the Prometheus metrics of the daemon (gitops-rigger-design.md
// 5.8), served as text at GET /metrics. A nil *Metrics records nothing.
type Metrics struct {
	mu sync.Mutex

	runs          map[labels]float64 // binding, result
	durations     map[string]*histogram
	polls         map[labels]float64 // binding, result
	webhooks      map[labels]float64 // provider, result
	notifications map[labels]float64 // notification, result

	// Read from the status of each binding whenever it is written.
	lastApplied map[string]float64 // unix seconds
	drifted     map[string]float64
	failures    map[string]float64
	degraded    map[string]float64
	paused      map[string]float64

	// The nodes (DaemonConfig.NodeCheck). nodeChecks are the checks by their
	// result, nil without the check. The rest is of the last one that did not
	// fail, and certificates is nil before it.
	nodeChecks   map[string]float64
	nodes        nodeCounts
	certificates map[string]float64 // unix seconds
}

// labels are the two label values of a counter.
type labels [2]string

// histogram is a histogram of run durations.
type histogram struct {
	counts []float64 // per bucket of runDurationBuckets, not cumulative
	sum    float64
	count  float64
}

// NewMetrics returns empty metrics.
func NewMetrics() *Metrics {
	return &Metrics{
		runs: map[labels]float64{}, durations: map[string]*histogram{}, polls: map[labels]float64{},
		webhooks: map[labels]float64{}, notifications: map[labels]float64{},
		lastApplied: map[string]float64{}, drifted: map[string]float64{}, failures: map[string]float64{},
		degraded: map[string]float64{}, paused: map[string]float64{},
	}
}

// ran records a run of a binding: its result (an outcome, failed or
// skipped) and, for a run that ran, how long it took.
func (m *Metrics) ran(binding, result string, took time.Duration) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.runs[labels{binding, result}]++
	if took <= 0 {
		return
	}
	h, ok := m.durations[binding]
	if !ok {
		h = &histogram{counts: make([]float64, len(runDurationBuckets))}
		m.durations[binding] = h
	}
	s := took.Seconds()
	h.sum += s
	h.count++
	if i, _ := slices.BinarySearch(runDurationBuckets, s); i < len(runDurationBuckets) {
		h.counts[i]++
	}
}

// polled records a poll of a binding: ok or error.
func (m *Metrics) polled(binding, result string) {
	m.count(func() map[labels]float64 { return m.polls }, binding, result)
}

// Webhook records a webhook delivery: accepted, ignored (no binding wants
// the event), unauthorized or invalid.
func (m *Metrics) Webhook(provider, result string) {
	if provider == "" {
		provider = "unknown"
	}
	m.count(func() map[labels]float64 { return m.webhooks }, provider, result)
}

// notified records a notification delivery: sent or failed.
func (m *Metrics) notified(name, result string) {
	m.count(func() map[labels]float64 { return m.notifications }, name, result)
}

func (m *Metrics) count(of func() map[labels]float64, a, b string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	of()[labels{a, b}]++
}

// observe takes the gauges of a binding from its status.
func (m *Metrics) observe(binding string, st *BindingStatus) {
	if m == nil || st == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if !st.LastApplied.IsZero() {
		m.lastApplied[binding] = float64(st.LastApplied.Unix())
	}
	m.drifted[binding] = float64(len(st.Drifted))
	m.failures[binding] = float64(st.ConsecutiveFailures)
	m.degraded[binding] = boolValue(st.Phase == PhaseDegraded)
	m.paused[binding] = boolValue(st.Paused)
}

func boolValue(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// watchNodes makes the metrics have the nodes.
func (m *Metrics) watchNodes() {
	m.nodeChecks = map[string]float64{"ok": 0, "error": 0}
}

// nodesChecked records a check of the nodes: its numbers, and the ends of all
// certificates in place of the ones of the check before.
func (m *Metrics) nodesChecked(count nodeCounts, certificates map[string]float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nodeChecks["ok"]++
	m.nodes, m.certificates = count, certificates
}

func (m *Metrics) nodeCheckFailed() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.nodeChecks["error"]++
}

// ServeHTTP writes the metrics in the Prometheus text format.
func (m *Metrics) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	m.Write(w)
}

// Write writes the metrics in the Prometheus text format. Nobody waits for w: a client
// that does not read would hold up the runs, which count.
func (m *Metrics) Write(w io.Writer) {
	var b bytes.Buffer
	m.collect(&b)
	_, _ = w.Write(b.Bytes()) // the client is gone
}

func (m *Metrics) collect(w io.Writer) {
	m.mu.Lock()
	defer m.mu.Unlock()

	counter(w, "runs_total", "Runs of a binding by result: applied, in-sync, planned, destroyed, failed, skipped.", "binding", "result", m.runs)

	fmt.Fprintf(w, "# HELP %srun_duration_seconds How long the runs of a binding took.\n# TYPE %srun_duration_seconds histogram\n", metricPrefix, metricPrefix)
	for _, b := range sortedKeys(m.durations) {
		h := m.durations[b]
		var cum float64
		for i, le := range runDurationBuckets {
			cum += h.counts[i]
			fmt.Fprintf(w, "%srun_duration_seconds_bucket{binding=%s,le=\"%s\"} %s\n", metricPrefix, quote(b), number(le), number(cum))
		}
		fmt.Fprintf(w, "%srun_duration_seconds_bucket{binding=%s,le=\"+Inf\"} %s\n", metricPrefix, quote(b), number(h.count))
		fmt.Fprintf(w, "%srun_duration_seconds_sum{binding=%s} %s\n", metricPrefix, quote(b), number(h.sum))
		fmt.Fprintf(w, "%srun_duration_seconds_count{binding=%s} %s\n", metricPrefix, quote(b), number(h.count))
	}

	gauge(w, "last_applied_timestamp_seconds", "When a binding last applied a commit, in Unix seconds; time() minus it is the time since the last good apply.", m.lastApplied)
	gauge(w, "drifted_releases", "Releases of a binding that drifted at the last drift check.", m.drifted)
	gauge(w, "consecutive_failures", "Failed runs of a binding since its last good one.", m.failures)
	gauge(w, "degraded", "1 when a binding is Degraded: it failed max_failures times and waits for a new commit or gitops sync.", m.degraded)
	gauge(w, "paused", "1 when a binding is paused.", m.paused)
	counter(w, "polls_total", "Polls of the head of a binding by result: ok or error.", "binding", "result", m.polls)
	counter(w, "webhook_deliveries_total", "Webhook deliveries by provider and result: accepted, ignored, unauthorized or invalid.", "provider", "result", m.webhooks)
	counter(w, "notifications_total", "Notifications by name and result: sent or failed.", "notification", "result", m.notifications)
	m.writeNodes(w)
}

// writeNodes writes the metrics of the nodes, whose names have no gitops: they are not
// about a binding. Without the check there is none, and before the first one that did not
// fail no number of nodes.
func (m *Metrics) writeNodes(w io.Writer) {
	if m.nodeChecks == nil {
		return
	}
	family := func(name, kind, help string) {
		fmt.Fprintf(w, "# HELP norca_deployer_%s %s\n# TYPE norca_deployer_%s %s\n", name, help, name, kind)
	}
	family("node_checks_total", "counter", "Checks of the nodes by result: ok or error. The other metrics of the nodes are those of the last one that was ok.")
	for _, result := range sortedKeys(m.nodeChecks) {
		fmt.Fprintf(w, "norca_deployer_node_checks_total{result=%s} %s\n", quote(result), number(m.nodeChecks[result]))
	}
	if m.certificates == nil {
		return
	}
	nodes := func(name string, n int, help string) {
		family(name, "gauge", help)
		fmt.Fprintf(w, "norca_deployer_%s %d\n", name, n)
	}
	nodes("nodes_drifted", m.nodes.differ, "Installed nodes that differ from the plan. A node that the last check did not compare counts as before.")
	nodes("nodes_not_compared", m.nodes.uncompared, "Installed nodes that the last check reached and could not compare to the end. The firewall rules of a node can need an address that only another node knows.")
	nodes("nodes_unreachable", m.nodes.unreached, "Installed nodes that the last check did not reach.")
	family("certificate_expiry_timestamp_seconds", "gauge", "When a certificate ends, in Unix seconds: of the CAs and clients on the machine of the daemon, and of each installed node.")
	for _, c := range sortedKeys(m.certificates) {
		fmt.Fprintf(w, "norca_deployer_certificate_expiry_timestamp_seconds{certificate=%s} %s\n", quote(c), number(m.certificates[c]))
	}
}

func counter(w io.Writer, name, help, first, second string, values map[labels]float64) {
	fmt.Fprintf(w, "# HELP %s%s %s\n# TYPE %s%s counter\n", metricPrefix, name, help, metricPrefix, name)
	keys := make([]labels, 0, len(values))
	for k := range values {
		keys = append(keys, k)
	}
	slices.SortFunc(keys, func(a, b labels) int { return strings.Compare(a[0]+"\x00"+a[1], b[0]+"\x00"+b[1]) })
	for _, k := range keys {
		fmt.Fprintf(w, "%s%s{%s=%s,%s=%s} %s\n", metricPrefix, name, first, quote(k[0]), second, quote(k[1]), number(values[k]))
	}
}

func gauge(w io.Writer, name, help string, values map[string]float64) {
	fmt.Fprintf(w, "# HELP %s%s %s\n# TYPE %s%s gauge\n", metricPrefix, name, help, metricPrefix, name)
	for _, b := range sortedKeys(values) {
		fmt.Fprintf(w, "%s%s{binding=%s} %s\n", metricPrefix, name, quote(b), number(values[b]))
	}
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// quote is a label value of the text format: backslash, quote and newline
// escaped.
func quote(v string) string {
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(v) + `"`
}

func number(v float64) string { return strconv.FormatFloat(v, 'g', -1, 64) }
