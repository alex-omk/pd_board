// Package probes serves the Kubernetes liveness and readiness endpoints.
//
// Liveness (/livez, also /healthz) only says the process is serving HTTP:
// restarting the pod would not fix anything else. Readiness (/readyz) also
// runs the checks (the SQLite database) and turns 503 as soon as shutdown
// starts, so the pod is taken out of the Service before it stops listening.
// PagerDuty is deliberately not checked: each user brings their own
// credential, and a PagerDuty outage is not fixed by sending traffic
// elsewhere.
package probes

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"sync/atomic"
	"time"
)

const checkTimeout = 2 * time.Second

// Check returns an error when a dependency isn't usable.
type Check struct {
	Name string
	Run  func(context.Context) error
}

type Probes struct {
	checks   []Check
	draining atomic.Bool
	log      *slog.Logger
}

func New(log *slog.Logger, checks ...Check) *Probes {
	return &Probes{checks: checks, log: log}
}

// Drain makes readiness fail from now on (shutdown has started).
func (p *Probes) Drain() { p.draining.Store(true) }

// Live answers 200 while the process can serve requests.
func (p *Probes) Live(w http.ResponseWriter, _ *http.Request) {
	reply(w, http.StatusOK, "ok")
}

// Ready answers 200 when every check passes and shutdown hasn't started.
func (p *Probes) Ready(w http.ResponseWriter, r *http.Request) {
	if p.draining.Load() {
		reply(w, http.StatusServiceUnavailable, "shutting down")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), checkTimeout)
	defer cancel()
	for _, c := range p.checks {
		if err := c.Run(ctx); err != nil {
			p.log.Warn("readiness check failed", "check", c.Name, "err", err)
			reply(w, http.StatusServiceUnavailable, fmt.Sprintf("%s: not ready", c.Name))
			return
		}
	}
	reply(w, http.StatusOK, "ok")
}

func reply(w http.ResponseWriter, status int, msg string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	fmt.Fprintln(w, msg)
}
