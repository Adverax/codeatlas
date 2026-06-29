// Package metrics implements the Metrics & Logs Store / Exposer (COMP-031) of the
// CTX-006 Platform Observability context.
//
// It is a dependency-free, concurrency-safe metrics registry that exposes
// counters, gauges, and histograms in the Prometheus text exposition format
// (version 0.0.4) over an http.Handler bound to /metrics. Per ADR-0009 the
// observability mechanism is a shared in-process library with no separate
// service; this registry is the in-process store and the /metrics handler is the
// Prometheus-compatible exposer.
//
// Emission (Counter.Add, Gauge.Set, Histogram.Observe) never blocks beyond a
// short mutex and never panics on the caller's hot path: malformed calls (label
// arity mismatch) are silently dropped rather than propagated, because telemetry
// must never take down the pipeline it is observing.
package metrics

import (
	"math"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
)

// seriesSep separates label values when computing a series key. It is a byte that
// cannot appear in a Prometheus label value, so distinct label tuples never
// collide.
const seriesSep = "\xff"

// metricType is the Prometheus metric kind of a family.
type metricType int

const (
	typeCounter metricType = iota
	typeGauge
	typeHistogram
)

func (t metricType) String() string {
	switch t {
	case typeCounter:
		return "counter"
	case typeGauge:
		return "gauge"
	case typeHistogram:
		return "histogram"
	default:
		return "untyped"
	}
}

// DefaultLatencyBuckets are Prometheus-style second-valued upper bounds suitable
// for the retrieval/reranking/LLM/answer latency histograms (ADR-0009).
var DefaultLatencyBuckets = []float64{
	0.005, 0.01, 0.025, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30, 60,
}

// Registry is a goroutine-safe collection of metric families rendered in the
// Prometheus text exposition format. The zero value is not usable; construct one
// with NewRegistry.
type Registry struct {
	mu       sync.Mutex
	order    []string
	families map[string]*family
}

// NewRegistry returns an empty Registry.
func NewRegistry() *Registry {
	return &Registry{families: make(map[string]*family)}
}

type family struct {
	name       string
	help       string
	typ        metricType
	labelNames []string
	buckets    []float64 // histogram only; sorted ascending upper bounds
	mu         sync.Mutex
	order      []string
	series     map[string]*sample
}

type sample struct {
	labels []string
	value  float64  // counter / gauge
	counts []uint64 // histogram: cumulative count per bucket index
	sum    float64
	count  uint64
}

// register returns the family for name, creating it if absent. If a family with
// the same name already exists it is returned as-is (idempotent registration);
// this keeps emit points panic-free even if two callers register the same
// metric.
func (r *Registry) register(name, help string, typ metricType, labelNames []string, buckets []float64) *family {
	r.mu.Lock()
	defer r.mu.Unlock()
	if f, ok := r.families[name]; ok {
		return f
	}
	f := &family{
		name:       name,
		help:       help,
		typ:        typ,
		labelNames: append([]string(nil), labelNames...),
		buckets:    append([]float64(nil), buckets...),
		series:     make(map[string]*sample),
	}
	r.families[name] = f
	r.order = append(r.order, name)
	return f
}

// sampleFor returns (creating if needed) the sample for the given label values.
// It returns nil when the label arity does not match the family, signalling the
// caller to drop the emission rather than panic.
func (f *family) sampleFor(labelValues []string) *sample {
	if len(labelValues) != len(f.labelNames) {
		return nil
	}
	key := strings.Join(labelValues, seriesSep)
	f.mu.Lock()
	defer f.mu.Unlock()
	s, ok := f.series[key]
	if !ok {
		s = &sample{labels: append([]string(nil), labelValues...)}
		if f.typ == typeHistogram {
			s.counts = make([]uint64, len(f.buckets))
		}
		f.series[key] = s
		f.order = append(f.order, key)
	}
	return s
}

// Counter is a monotonically increasing metric family.
type Counter struct{ fam *family }

// NewCounter registers (or returns the existing) counter family.
func (r *Registry) NewCounter(name, help string, labelNames ...string) *Counter {
	return &Counter{fam: r.register(name, help, typeCounter, labelNames, nil)}
}

// Inc adds 1 for the given label values. A label arity mismatch is dropped.
func (c *Counter) Inc(labelValues ...string) { c.Add(1, labelValues...) }

// Add increases the counter by delta (delta < 0 or non-finite is ignored,
// counters never decrease and NaN/Inf would poison the sum). A label arity
// mismatch is dropped.
func (c *Counter) Add(delta float64, labelValues ...string) {
	if delta < 0 || math.IsNaN(delta) || math.IsInf(delta, 0) {
		return
	}
	s := c.fam.sampleFor(labelValues)
	if s == nil {
		return
	}
	c.fam.mu.Lock()
	s.value += delta
	c.fam.mu.Unlock()
}

// Gauge is a metric family whose value can go up or down.
type Gauge struct{ fam *family }

// NewGauge registers (or returns the existing) gauge family.
func (r *Registry) NewGauge(name, help string, labelNames ...string) *Gauge {
	return &Gauge{fam: r.register(name, help, typeGauge, labelNames, nil)}
}

// Set assigns v for the given label values. Non-finite values (NaN, ±Inf) are
// dropped for symmetry with Counter and Histogram — they would corrupt the
// rendered output. A label arity mismatch is also dropped.
func (g *Gauge) Set(v float64, labelValues ...string) {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return
	}
	s := g.fam.sampleFor(labelValues)
	if s == nil {
		return
	}
	g.fam.mu.Lock()
	s.value = v
	g.fam.mu.Unlock()
}

// Add adjusts the gauge by delta (may be negative). Non-finite values (NaN,
// ±Inf) are dropped for symmetry with Counter and Histogram. A label arity
// mismatch is also dropped.
func (g *Gauge) Add(delta float64, labelValues ...string) {
	if math.IsNaN(delta) || math.IsInf(delta, 0) {
		return
	}
	s := g.fam.sampleFor(labelValues)
	if s == nil {
		return
	}
	g.fam.mu.Lock()
	s.value += delta
	g.fam.mu.Unlock()
}

// Histogram is a metric family that buckets observations.
type Histogram struct{ fam *family }

// NewHistogram registers (or returns the existing) histogram family. Buckets are
// upper bounds; they are sorted ascending and an implicit +Inf bucket is always
// rendered. If buckets is empty, DefaultLatencyBuckets is used.
func (r *Registry) NewHistogram(name, help string, buckets []float64, labelNames ...string) *Histogram {
	if len(buckets) == 0 {
		buckets = DefaultLatencyBuckets
	}
	b := append([]float64(nil), buckets...)
	sort.Float64s(b)
	return &Histogram{fam: r.register(name, help, typeHistogram, labelNames, b)}
}

// Observe records a single value. Non-finite values (NaN, ±Inf) are dropped
// because they would permanently poison the histogram sum. A label arity
// mismatch is also dropped.
func (h *Histogram) Observe(v float64, labelValues ...string) {
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return
	}
	s := h.fam.sampleFor(labelValues)
	if s == nil {
		return
	}
	h.fam.mu.Lock()
	for i, ub := range h.fam.buckets {
		if v <= ub {
			s.counts[i]++
		}
	}
	s.sum += v
	s.count++
	h.fam.mu.Unlock()
}

// Handler returns an http.Handler that writes the registry in Prometheus text
// exposition format. It is safe for concurrent scrapes.
func (r *Registry) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		var b strings.Builder
		r.WriteText(&b)
		_, _ = w.Write([]byte(b.String()))
	})
}

// WriteText renders the registry in the Prometheus text exposition format.
func (r *Registry) WriteText(w *strings.Builder) {
	r.mu.Lock()
	names := append([]string(nil), r.order...)
	fams := make([]*family, 0, len(names))
	for _, n := range names {
		fams = append(fams, r.families[n])
	}
	r.mu.Unlock()

	for _, f := range fams {
		f.writeText(w)
	}
}

func (f *family) writeText(w *strings.Builder) {
	f.mu.Lock()
	defer f.mu.Unlock()

	if f.help != "" {
		w.WriteString("# HELP ")
		w.WriteString(f.name)
		w.WriteByte(' ')
		w.WriteString(escapeHelp(f.help))
		w.WriteByte('\n')
	}
	w.WriteString("# TYPE ")
	w.WriteString(f.name)
	w.WriteByte(' ')
	w.WriteString(f.typ.String())
	w.WriteByte('\n')

	for _, key := range f.order {
		s := f.series[key]
		switch f.typ {
		case typeHistogram:
			f.writeHistogram(w, s)
		default:
			w.WriteString(f.name)
			writeLabels(w, f.labelNames, s.labels, "", "")
			w.WriteByte(' ')
			w.WriteString(formatFloat(s.value))
			w.WriteByte('\n')
		}
	}
}

func (f *family) writeHistogram(w *strings.Builder, s *sample) {
	for i, ub := range f.buckets {
		w.WriteString(f.name)
		w.WriteString("_bucket")
		writeLabels(w, f.labelNames, s.labels, "le", formatFloat(ub))
		w.WriteByte(' ')
		w.WriteString(strconv.FormatUint(s.counts[i], 10))
		w.WriteByte('\n')
	}
	// +Inf bucket equals the total observation count.
	w.WriteString(f.name)
	w.WriteString("_bucket")
	writeLabels(w, f.labelNames, s.labels, "le", "+Inf")
	w.WriteByte(' ')
	w.WriteString(strconv.FormatUint(s.count, 10))
	w.WriteByte('\n')

	w.WriteString(f.name)
	w.WriteString("_sum")
	writeLabels(w, f.labelNames, s.labels, "", "")
	w.WriteByte(' ')
	w.WriteString(formatFloat(s.sum))
	w.WriteByte('\n')

	w.WriteString(f.name)
	w.WriteString("_count")
	writeLabels(w, f.labelNames, s.labels, "", "")
	w.WriteByte(' ')
	w.WriteString(strconv.FormatUint(s.count, 10))
	w.WriteByte('\n')
}

// writeLabels renders {k="v",...} including an optional extra label (used for the
// histogram "le" label). It writes nothing when there are no labels at all.
func writeLabels(w *strings.Builder, names, values []string, extraKey, extraVal string) {
	if len(names) == 0 && extraKey == "" {
		return
	}
	w.WriteByte('{')
	first := true
	for i, n := range names {
		if !first {
			w.WriteByte(',')
		}
		first = false
		w.WriteString(n)
		w.WriteString(`="`)
		w.WriteString(escapeLabelValue(values[i]))
		w.WriteByte('"')
	}
	if extraKey != "" {
		if !first {
			w.WriteByte(',')
		}
		w.WriteString(extraKey)
		w.WriteString(`="`)
		w.WriteString(escapeLabelValue(extraVal))
		w.WriteByte('"')
	}
	w.WriteByte('}')
}

func formatFloat(v float64) string {
	return strconv.FormatFloat(v, 'g', -1, 64)
}

func escapeHelp(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, "\n", `\n`)
	return s
}

func escapeLabelValue(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	s = strings.ReplaceAll(s, "\n", `\n`)
	return s
}
