package metrics

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestPagerDutyOp(t *testing.T) {
	for path, want := range map[string]string{
		"/incidents":                       "GET /incidents",
		"/incidents/Q1ABCD2EFGH3IJ":        "GET /incidents/{id}",
		"/incidents/Q1ABCD2EFGH3IJ/alerts": "GET /incidents/{id}/alerts",
		"/incidents/PABC123/log_entries":   "GET /incidents/{id}/log_entries",
		"/users/me":                        "GET /users/me",
	} {
		if got := PagerDutyOp("GET", path); got != want {
			t.Errorf("%s: got %q, want %q", path, got, want)
		}
	}
}

func scrape(t *testing.T) string {
	t.Helper()
	rec := httptest.NewRecorder()
	Handler().ServeHTTP(rec, httptest.NewRequest("GET", "/metrics", nil))
	b, _ := io.ReadAll(rec.Body)
	return string(b)
}

func TestInstrumentAndScrape(t *testing.T) {
	h := Instrument(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/missing" {
			http.NotFound(w, r)
			return
		}
		w.Write([]byte("ok"))
	}), func(r *http.Request) string { return "GET /test" })
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/x", nil))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/missing", nil))
	PagerDutyRequest("PUT", "/incidents/Q1ABCD2EFGH3IJ", 0, 10*time.Millisecond)
	Gauge("test_gauge", "test", func() float64 { return 7 })

	out := scrape(t)
	for _, want := range []string{
		`pdboard_http_requests_total{code="200",method="GET",route="GET /test"} 1`,
		`pdboard_http_requests_total{code="404",method="GET",route="GET /test"} 1`,
		`pdboard_http_request_duration_seconds_bucket{method="GET",route="GET /test"`,
		`pdboard_pagerduty_requests_total{code="error",op="PUT /incidents/{id}"} 1`,
		`pdboard_test_gauge 7`,
		`go_goroutines`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("scrape missing %q", want)
		}
	}
}
