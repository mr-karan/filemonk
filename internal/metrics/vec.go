package metrics

import (
	"strings"
	"sync"

	vm "github.com/VictoriaMetrics/metrics"
)

// maxLabels bounds the cache key so it stays a comparable array that the
// compiler can keep on the stack. Nothing here needs more than three labels;
// a vec declared with more panics at init rather than silently dropping one.
const maxLabels = 3

type labelValues [maxLabels]string

// The metrics library has no label-vector type: label values live inside the
// metric name. Rendering that name per observation would put string building
// on paths as hot as the HTTP middleware, so a vec renders it once per label
// tuple and hands back the resolved metric afterwards.
type vec[T any] struct {
	name   string
	labels []string
	create func(name string) T

	mu       sync.RWMutex
	resolved map[labelValues]T
}

// declared records every metric name this package defines.
//
// A contract test needs to know what is *declarable*, not what happens to have
// been observed: a vec registers its children the first time a label tuple is
// used, so an untouched counter is absent from the registry while being
// perfectly real. Checking a scrape instead is how you conclude that
// filemonk_http_requests_total does not exist on an instance that has served no
// requests.
var declared []string

func declare(name string) string {
	declared = append(declared, name)
	return name
}

// Declared lists every metric name this build defines, in declaration order.
func Declared() []string {
	out := make([]string, len(declared))
	copy(out, declared)
	return out
}

func newVec[T any](name string, labels []string, create func(string) T) *vec[T] {
	declare(name)
	if len(labels) > maxLabels {
		panic("metrics: " + name + " declares more labels than the cache key holds")
	}
	return &vec[T]{
		name:     name,
		labels:   labels,
		create:   create,
		resolved: make(map[labelValues]T),
	}
}

func (v *vec[T]) with(values []string) T {
	if len(values) != len(v.labels) {
		panic("metrics: " + v.name + " needs a value for every label")
	}

	var key labelValues
	copy(key[:], values)

	v.mu.RLock()
	m, ok := v.resolved[key]
	v.mu.RUnlock()
	if ok {
		return m
	}

	// create is a GetOrCreate, so racing callers converge on one metric and
	// the last write of an identical pointer is harmless.
	m = v.create(v.render(values))
	v.mu.Lock()
	v.resolved[key] = m
	v.mu.Unlock()
	return m
}

func (v *vec[T]) render(values []string) string {
	var b strings.Builder
	b.WriteString(v.name)
	b.WriteByte('{')
	for i, label := range v.labels {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(label)
		b.WriteString(`="`)
		b.WriteString(escapeLabelValue(values[i]))
		b.WriteByte('"')
	}
	b.WriteByte('}')
	return b.String()
}

// The library panics on a name it cannot parse back into labels, and label
// values here carry request paths, so a quote arriving in a URL would take the
// process down with it.
func escapeLabelValue(s string) string {
	if !strings.ContainsAny(s, "\\\"\n") {
		return s
	}
	return labelValueEscaper.Replace(s)
}

var labelValueEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

type CounterVec struct{ v *vec[*vm.Counter] }

func newCounterVec(name string, labels ...string) *CounterVec {
	return &CounterVec{v: newVec(name, labels, vm.GetOrCreateCounter)}
}

func (c *CounterVec) WithLabelValues(values ...string) *vm.Counter { return c.v.with(values) }

type HistogramVec struct{ v *vec[*vm.PrometheusHistogram] }

// Buckets are explicit rather than the library's own auto-bucketing.
//
// The auto-bucketed form exports `vmrange` labels, which only VictoriaMetrics
// can turn back into a quantile; Prometheus's histogram_quantile() needs `le`.
// Explicit bounds work in both, so they are what a metric anyone might scrape
// should carry. The cost is a fixed series count per label tuple instead of one
// that adapts to the observed range.
func newHistogramVec(name string, bounds []float64, labels ...string) *HistogramVec {
	return &HistogramVec{v: newVec(name, labels, func(n string) *vm.PrometheusHistogram {
		return vm.GetOrCreatePrometheusHistogramExt(n, bounds)
	})}
}

// Bucket bounds, chosen per metric because a set that suits a sub-second HTTP
// request tells you nothing useful about a job that runs for ten minutes.
var (
	// latencySeconds matches Prometheus's own default bounds, which are aimed
	// at request latencies in the millisecond-to-second range.
	latencySeconds = []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10}

	// jobSeconds runs much further out: a reaper pass over a large instance is
	// expected to take minutes, and bounds that stop at 10s would put every run
	// in the overflow bucket where it says nothing.
	jobSeconds = []float64{.1, .5, 1, 5, 10, 30, 60, 300, 600, 1800}

	// responseBytes spans an API response through to a streamed download.
	responseBytes = []float64{256, 1 << 10, 4 << 10, 16 << 10, 64 << 10, 256 << 10, 1 << 20, 4 << 20, 16 << 20, 64 << 20}
)

func (h *HistogramVec) WithLabelValues(values ...string) *vm.PrometheusHistogram {
	return h.v.with(values)
}
