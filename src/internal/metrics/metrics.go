// Package metrics holds the board's Prometheus metrics and serves them.
// Labels are bounded: routes are mux patterns, PagerDuty paths have their IDs
// replaced, and nothing identifies a user or a credential.
package metrics

import (
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"
)

const ns = "pdboard"

var (
	registry = prometheus.NewRegistry()

	httpRequests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: ns, Name: "http_requests_total",
		Help: "HTTP requests served, by route (mux pattern), method and status code.",
	}, []string{"route", "method", "code"})
	httpDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: ns, Name: "http_request_duration_seconds",
		Help:    "Time to serve HTTP requests, by route and method.",
		Buckets: []float64{.005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5, 10, 30},
	}, []string{"route", "method"})

	pdRequests = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: ns, Name: "pagerduty_requests_total",
		Help: "Requests to the PagerDuty REST API (each retry counts), by operation and status code (\"error\" = no response).",
	}, []string{"op", "code"})
	pdDuration = prometheus.NewHistogramVec(prometheus.HistogramOpts{
		Namespace: ns, Name: "pagerduty_request_duration_seconds",
		Help:    "PagerDuty REST API response time, by operation.",
		Buckets: []float64{.05, .1, .25, .5, 1, 2.5, 5, 10, 30},
	}, []string{"op"})

	// Polls counts incident list refreshes: result is "ok" or "error".
	Polls = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: ns, Name: "polls_total",
		Help: "Incident list refreshes from PagerDuty, by result.",
	}, []string{"result"})
	// PollDuration is how long a successful refresh took (all pages).
	PollDuration = prometheus.NewHistogram(prometheus.HistogramOpts{
		Namespace: ns, Name: "poll_duration_seconds",
		Help:    "Time to fetch the open incident list from PagerDuty.",
		Buckets: []float64{.1, .25, .5, 1, 2.5, 5, 10, 30, 60},
	})

	// Actions counts Acknowledge/Resolve/Reassign/Snooze: result is "ok",
	// "already_resolved", "not_acknowledged" (snooze) or "error".
	Actions = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: ns, Name: "incident_actions_total",
		Help: "Acknowledge, Resolve, Reassign and Snooze attempts, by action and result.",
	}, []string{"action", "result"})

	// Logins counts sign-in attempts: method is local, oidc, pagerduty or
	// api_key (the key entered after a password/OIDC sign-in); result is
	// "ok", "failed" or "blocked".
	Logins = prometheus.NewCounterVec(prometheus.CounterOpts{
		Namespace: ns, Name: "logins_total",
		Help: "Sign-in attempts, by method and result.",
	}, []string{"method", "result"})
)

func init() {
	registry.MustRegister(
		collectors.NewGoCollector(),
		collectors.NewProcessCollector(collectors.ProcessCollectorOpts{}),
		httpRequests, httpDuration, pdRequests, pdDuration, Polls, PollDuration, Actions, Logins,
	)
}

// Gauge registers a gauge whose value is read at scrape time.
func Gauge(name, help string, value func() float64) {
	registry.MustRegister(prometheus.NewGaugeFunc(prometheus.GaugeOpts{Namespace: ns, Name: name, Help: help}, value))
}

// Handler serves the metrics in the Prometheus text format.
func Handler() http.Handler {
	return promhttp.HandlerFor(registry, promhttp.HandlerOpts{Registry: registry})
}

// Instrument counts and times every request; route names the request for the
// labels (keep it to a fixed set, e.g. mux patterns).
func Instrument(next http.Handler, route func(*http.Request) string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		name := route(r)
		httpRequests.WithLabelValues(name, r.Method, strconv.Itoa(rec.status)).Inc()
		httpDuration.WithLabelValues(name, r.Method).Observe(time.Since(start).Seconds())
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (s *statusRecorder) WriteHeader(code int) {
	if !s.wrote {
		s.status, s.wrote = code, true
	}
	s.ResponseWriter.WriteHeader(code)
}

func (s *statusRecorder) Write(b []byte) (int, error) {
	s.wrote = true
	return s.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the real writer.
func (s *statusRecorder) Unwrap() http.ResponseWriter { return s.ResponseWriter }

// PagerDuty object IDs are upper-case letters and digits ("Q1ABCD2EFGH3IJ",
// "PABC123"); path words are lower-case ("alerts", "log_entries", "me"). Any
// segment that is all upper-case/digits or has a digit counts as an ID.
var pdIDRe = regexp.MustCompile(`^(?:[A-Z0-9]{2,}|[A-Za-z0-9]*[0-9][A-Za-z0-9]*)$`)

// PagerDutyOp turns a request into a bounded label: "GET /incidents/{id}/alerts".
func PagerDutyOp(method, path string) string {
	parts := strings.Split(path, "/")
	for i, p := range parts {
		if pdIDRe.MatchString(p) {
			parts[i] = "{id}"
		}
	}
	return method + " " + strings.Join(parts, "/")
}

// PagerDutyRequest records one PagerDuty API call; status 0 means no response.
func PagerDutyRequest(method, path string, status int, took time.Duration) {
	op := PagerDutyOp(method, path)
	code := "error"
	if status > 0 {
		code = strconv.Itoa(status)
	}
	pdRequests.WithLabelValues(op, code).Inc()
	pdDuration.WithLabelValues(op).Observe(took.Seconds())
}
