// Package metrics is a small Prometheus text-format exporter: counters, gauges
// and histograms with labels, and nothing else.
package metrics

import (
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
)

// Registry holds every metric and writes them in a stable order.
type Registry struct {
	mu      sync.Mutex
	metrics []*Metric
}

// Metric is a counter, gauge or histogram family.
type Metric struct {
	mu      sync.Mutex
	name    string
	help    string
	kind    string
	labels  []string
	buckets []float64
	values  map[string]*series
}

type series struct {
	labelValues []string
	value       float64
	counts      []uint64 // histogram: one per bucket, then +Inf
	sum         float64
}

func (r *Registry) add(m *Metric) *Metric {
	r.mu.Lock()
	defer r.mu.Unlock()
	m.values = map[string]*series{}
	r.metrics = append(r.metrics, m)
	return m
}

// Counter registers a monotonically increasing value.
func (r *Registry) Counter(name, help string, labels ...string) *Metric {
	return r.add(&Metric{name: name, help: help, kind: "counter", labels: labels})
}

// Gauge registers a value that is set, not accumulated.
func (r *Registry) Gauge(name, help string, labels ...string) *Metric {
	return r.add(&Metric{name: name, help: help, kind: "gauge", labels: labels})
}

// Histogram registers a distribution with the given upper bounds.
func (r *Registry) Histogram(name, help string, buckets []float64, labels ...string) *Metric {
	return r.add(&Metric{name: name, help: help, kind: "histogram", labels: labels, buckets: buckets})
}

func (m *Metric) get(labelValues []string) *series {
	if len(labelValues) != len(m.labels) {
		panic(fmt.Sprintf("metric %s: got %d label values, want %d", m.name, len(labelValues), len(m.labels)))
	}
	key := strings.Join(labelValues, "\xff")
	s, ok := m.values[key]
	if !ok {
		s = &series{labelValues: append([]string(nil), labelValues...)}
		if m.kind == "histogram" {
			s.counts = make([]uint64, len(m.buckets)+1)
		}
		m.values[key] = s
	}
	return s
}

// Add increases a counter (or moves a gauge) by v.
func (m *Metric) Add(v float64, labelValues ...string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.get(labelValues).value += v
}

// Set sets a gauge.
func (m *Metric) Set(v float64, labelValues ...string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.get(labelValues).value = v
}

// Observe records one value in a histogram.
func (m *Metric) Observe(v float64, labelValues ...string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.get(labelValues)
	s.sum += v
	i := sort.SearchFloat64s(m.buckets, v)
	s.counts[i]++
}

// Value returns a counter or gauge's current value, for tests.
func (m *Metric) Value(labelValues ...string) float64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.get(labelValues).value
}

var escaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

func labelText(names, values []string, extra ...string) string {
	parts := make([]string, 0, len(names)+1)
	for i, n := range names {
		parts = append(parts, n+`="`+escaper.Replace(values[i])+`"`)
	}
	parts = append(parts, extra...)
	if len(parts) == 0 {
		return ""
	}
	return "{" + strings.Join(parts, ",") + "}"
}

// WriteTo writes every metric in the Prometheus text exposition format.
func (r *Registry) WriteTo(w io.Writer) (int64, error) {
	r.mu.Lock()
	metrics := append([]*Metric(nil), r.metrics...)
	r.mu.Unlock()
	var b strings.Builder
	for _, m := range metrics {
		m.mu.Lock()
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s %s\n", m.name, m.help, m.name, m.kind)
		keys := make([]string, 0, len(m.values))
		for k := range m.values {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			s := m.values[k]
			if m.kind != "histogram" {
				fmt.Fprintf(&b, "%s%s %g\n", m.name, labelText(m.labels, s.labelValues), s.value)
				continue
			}
			var cumulative uint64
			for i, bound := range m.buckets {
				cumulative += s.counts[i]
				le := fmt.Sprintf(`le="%g"`, bound)
				fmt.Fprintf(&b, "%s_bucket%s %d\n", m.name, labelText(m.labels, s.labelValues, le), cumulative)
			}
			cumulative += s.counts[len(m.buckets)]
			fmt.Fprintf(&b, "%s_bucket%s %d\n", m.name, labelText(m.labels, s.labelValues, `le="+Inf"`), cumulative)
			fmt.Fprintf(&b, "%s_sum%s %g\n", m.name, labelText(m.labels, s.labelValues), s.sum)
			fmt.Fprintf(&b, "%s_count%s %d\n", m.name, labelText(m.labels, s.labelValues), cumulative)
		}
		m.mu.Unlock()
	}
	n, err := io.WriteString(w, b.String())
	return int64(n), err
}
