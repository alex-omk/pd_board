package auth

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
)

func TestLogHandler(t *testing.T) {
	as := func(subject string) context.Context {
		return WithUser(context.Background(), User{Subject: subject})
	}
	for _, c := range []struct {
		name string
		ctx  context.Context
		by   string
		want string
	}{
		{"no user", context.Background(), "a@example.com", "msg=x pd=1 id=7 by=a@example.com"},
		{"the same person", as("a@example.com"), "A@example.com", "msg=x pd=1 id=7 user=a@example.com"},
		{"shared sign-in", as("oncall"), "a@example.com", "msg=x pd=1 id=7 by=a@example.com user=oncall"},
	} {
		var buf bytes.Buffer
		log := slog.New(LogHandler(slog.NewTextHandler(&buf, nil))).With("pd", 1)
		log.InfoContext(c.ctx, "x", "id", 7, "by", c.by)
		if out := strings.TrimSpace(buf.String()); !strings.HasSuffix(out, " "+c.want) {
			t.Errorf("%s: %s, want %s", c.name, out, c.want)
		}
	}
}
