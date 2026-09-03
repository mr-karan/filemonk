package metrics

import (
	"bytes"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	vm "github.com/VictoriaMetrics/metrics"
)

// metricRef finds filemonk_* names in an alert file or dashboard, including the
// _bucket/_sum/_count suffixes a histogram query uses.
var metricRef = regexp.MustCompile(`filemonk_[a-z0-9_]+`)

// TestShippedRulesReferenceRealMetrics is the check that was missing.
//
// Seven shipped alerts referred to metrics or labels the exporter does not
// emit: three named database metrics that were never implemented, three that
// selected result="failed" where the code says "failure", and one that selected
// a label the upload counter does not carry. Every one of them matched nothing,
// which is the worst way for an alert to fail — it stays silent through exactly
// the outage it was written for, and looks healthy on the rules page.
//
// This asserts against the *registered* set rather than a scrape, because a
// counter that has never been incremented is absent from a scrape while being
// perfectly real. Testing the scrape is how you get a false failure for a
// storage-error metric on an instance that has had no storage errors.
func TestShippedRulesReferenceRealMetrics(t *testing.T) {
	registered := registeredNames(t)

	for _, file := range []string{
		"../../deploy/prometheus/alerts.yml",
		"../../deploy/grafana/filemonk-dashboard.json",
	} {
		body, err := os.ReadFile(file)
		if err != nil {
			t.Fatalf("could not read %s: %v", file, err)
		}

		seen := map[string]bool{}
		for _, ref := range metricRef.FindAllString(string(body), -1) {
			if seen[ref] {
				continue
			}
			seen[ref] = true

			if !registered[base(ref)] {
				t.Errorf("%s references %q, which this build does not export.\n"+
					"Either the metric was never implemented or its name changed; "+
					"an alert on a metric that does not exist never fires.",
					filepath.Base(file), ref)
			}
		}
	}
}

// TestResultLabelVocabularyIsConsistent pins the label values a rule may rely on.
//
// The exporter used "failure" in one place and "failed" in another, and a rule
// written against the wrong one is indistinguishable from a healthy system.
func TestResultLabelVocabularyIsConsistent(t *testing.T) {
	// Emit one of each so the label appears in the registry.
	AuthAttempts.WithLabelValues("password", "failure").Inc()
	JobExecutions.WithLabelValues("contract_test", "failure").Inc()
	UploadOperations.WithLabelValues("tus", "failure").Inc()

	var buf bytes.Buffer
	vm.WritePrometheus(&buf, false)
	out := buf.String()

	for _, banned := range []string{`result="failed"`, `status="failed"`, `action="failed"`} {
		if strings.Contains(out, banned) {
			t.Errorf("the exporter emits %s; the agreed vocabulary is success/failure, "+
				"and a rule written against the other spelling matches nothing", banned)
		}
	}
	for _, want := range []string{
		`filemonk_auth_attempts_total{method="password",result="failure"}`,
		`filemonk_job_executions_total{job="contract_test",result="failure"}`,
		`filemonk_upload_operations_total{protocol="tus",action="failure"}`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("expected the exporter to emit %s", want)
		}
	}
}

// registeredNames lists every metric this build knows about, with label sets
// and histogram suffixes stripped.
func registeredNames(t *testing.T) map[string]bool {
	t.Helper()

	// The pool gauges are declared when they are registered, which production
	// does at startup.
	RegisterDBPool(func() DBPoolStats { return DBPoolStats{} })

	names := map[string]bool{}
	for _, name := range Declared() {
		names[base(name)] = true
	}

	// Plus whatever the library exposes on its own — Go runtime and process
	// metrics, which a dashboard may legitimately chart.
	var buf bytes.Buffer
	vm.WritePrometheus(&buf, true)
	for _, line := range strings.Split(buf.String(), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		name, _, _ := strings.Cut(line, " ")
		if i := strings.IndexByte(name, '{'); i >= 0 {
			name = name[:i]
		}
		names[base(name)] = true
	}

	if len(names) == 0 {
		t.Fatal("no metrics were declared, so this test would pass vacuously")
	}
	return names
}

// base strips the suffix a histogram query adds, so a rule that reads
// foo_bucket is checked against foo.
func base(name string) string {
	for _, suffix := range []string{"_bucket", "_sum", "_count"} {
		if strings.HasSuffix(name, suffix) {
			return strings.TrimSuffix(name, suffix)
		}
	}
	return name
}
