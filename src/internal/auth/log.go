package auth

import (
	"context"
	"log/slog"
	"strings"
)

// LogHandler adds user=… to the lines logged with the context of a signed-in
// user's request (InfoContext and the like), so the log says who did it. A
// redirect's by=… (their PagerDuty email) stays only when it says more than
// user, e.g. with the shared password sign-in.
func LogHandler(h slog.Handler) slog.Handler { return logHandler{h} }

type logHandler struct{ slog.Handler }

func (h logHandler) Handle(ctx context.Context, rec slog.Record) error {
	u, ok := UserFrom(ctx)
	if !ok {
		return h.Handler.Handle(ctx, rec)
	}
	out := slog.NewRecord(rec.Time, rec.Level, rec.Message, rec.PC)
	rec.Attrs(func(a slog.Attr) bool {
		if a.Key != "by" || !strings.EqualFold(a.Value.String(), u.Subject) {
			out.AddAttrs(a)
		}
		return true
	})
	out.AddAttrs(slog.String("user", u.Subject))
	return h.Handler.Handle(ctx, out)
}

func (h logHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return logHandler{h.Handler.WithAttrs(attrs)}
}

func (h logHandler) WithGroup(name string) slog.Handler {
	return logHandler{h.Handler.WithGroup(name)}
}
