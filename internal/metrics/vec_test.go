package metrics

import "testing"

// A request path reaches the HTTP metrics as a label value, so anyone can put
// a quote or a newline in one. The library panics on a metric name it cannot
// parse, which would make that a remote kill switch.
func TestVecAcceptsHostileLabelValues(t *testing.T) {
	for _, path := range []string{`/a"b`, `/a\b`, "/a\nb", `/a"},x{y="`} {
		HTTPRequestsTotal.WithLabelValues("GET", path, "4xx").Inc()
	}
}

func TestVecReturnsTheSameMetricForALabelTuple(t *testing.T) {
	first := JobExecutions.WithLabelValues("reconciler", "success")
	first.Inc()
	if got := JobExecutions.WithLabelValues("reconciler", "success").Get(); got != 1 {
		t.Fatalf("got %d, want 1", got)
	}
}
