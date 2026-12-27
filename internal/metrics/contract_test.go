package metrics

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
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

var (
	selectorRef = regexp.MustCompile(`(filemonk_[a-z0-9_]+)\{([^}]*)\}`)
	matcherRef  = regexp.MustCompile(`([a-z_]+)\s*(?:=~|!~|!=|=)`)
	groupingRef = regexp.MustCompile(`by\s*\(([^)]*)\)`)
)

// A query that names a label its metric does not have still returns data, but
// a filter matches nothing and a grouping merges every series.
func TestShippedQueriesUseLabelsTheMetricsHave(t *testing.T) {
	labels := registeredLabels(t)
	queries := shippedQueries(t)
	if len(queries) == 0 {
		t.Fatal("no queries were found, so this test would pass vacuously")
	}

	for _, query := range queries {
		for _, selector := range selectorRef.FindAllStringSubmatch(query, -1) {
			for _, matcher := range matcherRef.FindAllStringSubmatch(selector[2], -1) {
				if !slices.Contains(labels[base(selector[1])], matcher[1]) {
					t.Errorf("%q filters %s by %q, which it does not have", query, selector[1], matcher[1])
				}
			}
		}
		for _, grouping := range groupingRef.FindAllStringSubmatch(query, -1) {
			for label := range strings.SplitSeq(grouping[1], ",") {
				label = strings.TrimSpace(label)
				if label == "le" {
					continue
				}
				for _, metric := range metricRef.FindAllString(query, -1) {
					if !slices.Contains(labels[base(metric)], label) {
						t.Errorf("%q groups %s by %q, which it does not have", query, metric, label)
					}
				}
			}
		}
	}
}

// shippedQueries returns every query in the alert rules and the dashboard.
func shippedQueries(t *testing.T) []string {
	t.Helper()

	var rules struct {
		Groups []struct {
			Rules []struct {
				Expr string `yaml:"expr"`
			} `yaml:"rules"`
		} `yaml:"groups"`
	}
	body, err := os.ReadFile("../../deploy/prometheus/alerts.yml")
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(body, &rules); err != nil {
		t.Fatal(err)
	}

	var dashboard struct {
		Panels []struct {
			Targets []struct {
				Expr string `json:"expr"`
			} `json:"targets"`
		} `json:"panels"`
	}
	if body, err = os.ReadFile("../../deploy/grafana/filemonk-dashboard.json"); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(body, &dashboard); err != nil {
		t.Fatal(err)
	}

	var queries []string
	for _, group := range rules.Groups {
		for _, rule := range group.Rules {
			queries = append(queries, rule.Expr)
		}
	}
	for _, panel := range dashboard.Panels {
		for _, target := range panel.Targets {
			queries = append(queries, target.Expr)
		}
	}
	return queries
}

// registeredLabels maps each metric to its labels. The connection pool metrics
// are not declared, so theirs come from a scrape.
func registeredLabels(t *testing.T) map[string][]string {
	t.Helper()

	labels := Declared()
	rec := httptest.NewRecorder()
	Handler(func() DBPoolStats { return DBPoolStats{} }).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	for _, series := range selectorRef.FindAllStringSubmatch(rec.Body.String(), -1) {
		if _, declared := labels[base(series[1])]; declared {
			continue
		}
		for _, matcher := range matcherRef.FindAllStringSubmatch(series[2], -1) {
			labels[series[1]] = append(labels[series[1]], matcher[1])
		}
	}
	return labels
}

func TestMetricsExportResultLabelsUsedByAlerts(t *testing.T) {
	AuthAttempts.WithLabelValues("password", "failure").Inc()
	JobExecutions.WithLabelValues("contract_test", "failure").Inc()
	UploadOperations.WithLabelValues("tus", "failure").Inc()

	response := httptest.NewRecorder()
	Handler(func() DBPoolStats { return DBPoolStats{} }).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	out := response.Body.String()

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

	names := map[string]bool{}
	for name := range Declared() {
		names[base(name)] = true
	}

	// Plus whatever the library exposes on its own — Go runtime and process
	// metrics, which a dashboard may legitimately chart.
	rec := httptest.NewRecorder()
	Handler(func() DBPoolStats { return DBPoolStats{} }).ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	for _, line := range strings.Split(rec.Body.String(), "\n") {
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
