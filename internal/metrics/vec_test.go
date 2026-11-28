package metrics

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

func TestMetricsScrapeEscapesLabelsAndCountsByTuple(t *testing.T) {
	requests := HTTPRequestsTotal.WithLabelValues("GET", "/a\"\\\nb", "4xx")
	before := requests.Get()
	HTTPRequestsTotal.WithLabelValues("GET", "/a\"\\\nb", "4xx").Inc()
	HTTPRequestsTotal.WithLabelValues("GET", "/a\"\\\nb", "4xx").Inc()
	HTTPRequestsTotal.WithLabelValues("GET", "/another", "4xx").Inc()

	response := httptest.NewRecorder()
	Handler(func() DBPoolStats { return DBPoolStats{} }).ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("metrics status = %d, want 200", response.Code)
	}
	want := `filemonk_http_requests_total{method="GET",path="/a\"\\\nb",status="4xx"} ` + strconv.FormatUint(before+2, 10)
	for line := range strings.Lines(response.Body.String()) {
		if strings.TrimSpace(line) == want {
			return
		}
	}
	t.Errorf("metrics scrape is missing %s", want)
}
