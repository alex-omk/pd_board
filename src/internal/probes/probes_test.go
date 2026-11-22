package probes

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func call(h http.HandlerFunc) (int, string) {
	rec := httptest.NewRecorder()
	h(rec, httptest.NewRequest("GET", "/", nil))
	return rec.Code, rec.Body.String()
}

func TestProbes(t *testing.T) {
	var dbErr error
	p := New(slog.New(slog.DiscardHandler), Check{Name: "database", Run: func(context.Context) error { return dbErr }})

	if code, _ := call(p.Live); code != http.StatusOK {
		t.Errorf("live = %d", code)
	}
	if code, _ := call(p.Ready); code != http.StatusOK {
		t.Errorf("ready = %d", code)
	}

	dbErr = errors.New("disk I/O error")
	if code, body := call(p.Ready); code != http.StatusServiceUnavailable || !strings.Contains(body, "database") || strings.Contains(body, "disk I/O") {
		t.Errorf("ready with a failing check = %d %q (must name the check, not leak the error)", code, body)
	}
	if code, _ := call(p.Live); code != http.StatusOK {
		t.Error("a failing dependency must not fail liveness")
	}

	dbErr = nil
	p.Drain()
	if code, body := call(p.Ready); code != http.StatusServiceUnavailable || !strings.Contains(body, "shutting down") {
		t.Errorf("ready while draining = %d %q", code, body)
	}
	if code, _ := call(p.Live); code != http.StatusOK {
		t.Error("draining must not fail liveness")
	}
}
