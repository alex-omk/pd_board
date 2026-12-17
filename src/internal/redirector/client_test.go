package redirector

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

type seen struct {
	method, path, auth, ctype, body string
}

// serve answers every request with status and body, and records the last one.
func serve(t *testing.T, status int, body string) (*Client, *seen) {
	t.Helper()
	s := &seen{}
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		*s = seen{r.Method, r.URL.EscapedPath(), r.Header.Get("Authorization"), r.Header.Get("Content-Type"), string(b)}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		io.WriteString(w, body)
	}))
	t.Cleanup(ts.Close)
	return New(ts.URL+"/", "tok", nil), s
}

func TestProjects(t *testing.T) {
	c, s := serve(t, 200, `{"projects":[
		{"name":"api","events":0,"redirect":null},
		{"name":"knop","first_seen":"2026-12-01T10:00:00Z","last_seen":"2026-12-15T11:00:00Z","events":7,
		 "redirect":{"id":"rd_64af9ddf35","project":"knop","email":"a@example.com","until":"2026-12-16T09:00:00Z","created_at":"2026-12-15T12:28:00Z",
		  "created_by":"t@example.com","updated_at":"2026-12-15T14:02:10Z","updated_by":"o@example.com"}}]}`)
	ps, err := c.Projects(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if s.method != "GET" || s.path != "/api/v1/projects" || s.auth != "Bearer tok" {
		t.Errorf("request = %+v", s)
	}
	if len(ps) != 2 || ps[0].Redirect != nil || ps[1].Events != 7 || ps[1].LastSeen == nil {
		t.Fatalf("projects = %+v", ps)
	}
	rd := ps[1].Redirect
	if rd == nil || rd.ID != "rd_64af9ddf35" || rd.Email != "a@example.com" ||
		!rd.Until.Equal(time.Date(2026, 12, 16, 9, 0, 0, 0, time.UTC)) || rd.CreatedAt.IsZero() ||
		rd.CreatedBy != "t@example.com" || !rd.UpdatedAt.Equal(time.Date(2026, 12, 15, 14, 2, 10, 0, time.UTC)) ||
		rd.UpdatedBy != "o@example.com" || !rd.Changed() {
		t.Errorf("redirect = %+v", rd)
	}
}

// Until the first change updated_at equals created_at: not changed.
func TestChanged(t *testing.T) {
	at := time.Date(2026, 12, 15, 12, 28, 0, 0, time.UTC)
	for _, tc := range []struct {
		rd   Redirect
		want bool
	}{
		{Redirect{CreatedAt: at, UpdatedAt: at}, false},
		{Redirect{CreatedAt: at}, false}, // no updated_at
		{Redirect{CreatedAt: at, UpdatedAt: at.Add(time.Second)}, true},
	} {
		if got := tc.rd.Changed(); got != tc.want {
			t.Errorf("%+v: Changed() = %v", tc.rd, got)
		}
	}
}

// Until goes out in UTC and whole seconds; created_by always, the end that
// isn't given not at all.
func TestCreateBody(t *testing.T) {
	c, s := serve(t, 201, `{"id":"rd_1","project":"knop","email":"a@example.com","until":"2026-12-16T09:00:00Z","created_at":"2026-12-15T12:00:00Z"}`)
	kyiv := time.FixedZone("EET", 2*3600)
	rd, err := c.Create(context.Background(), "knop", Change{Email: "a@example.com",
		Until: time.Date(2026, 12, 16, 11, 0, 0, 500, kyiv)}, "me@example.com")
	if err != nil || rd.ID != "rd_1" {
		t.Fatal(rd, err)
	}
	if s.method != "POST" || s.path != "/api/v1/redirects" || s.ctype != "application/json" ||
		s.body != `{"project":"knop","email":"a@example.com","created_by":"me@example.com","until":"2026-12-16T09:00:00Z"}` {
		t.Errorf("request = %+v", s)
	}

	if _, err := c.Create(context.Background(), "knop", Change{Email: "a@example.com", Duration: "2h"}, "me@example.com"); err != nil {
		t.Fatal(err)
	}
	if s.body != `{"project":"knop","email":"a@example.com","created_by":"me@example.com","duration":"2h"}` {
		t.Errorf("body = %s", s.body)
	}
}

// PATCH sends updated_by and only what changes: never project or created_by,
// which pd-redirector refuses.
func TestUpdateAndEnd(t *testing.T) {
	c, s := serve(t, 200, `{"id":"rd/1","project":"knop","email":"b@example.com","until":"2026-12-16T09:00:00Z","created_at":"2026-12-15T12:00:00Z"}`)
	if _, err := c.Update(context.Background(), "rd/1", Change{Email: "b@example.com"}, "me@example.com"); err != nil {
		t.Fatal(err)
	}
	if s.method != "PATCH" || s.path != "/api/v1/redirects/rd%2F1" || s.body != `{"updated_by":"me@example.com","email":"b@example.com"}` {
		t.Errorf("update = %+v", s)
	}
	if _, err := c.Update(context.Background(), "rd_1", Change{Duration: "4h"}, "me@example.com"); err != nil {
		t.Fatal(err)
	}
	if s.body != `{"updated_by":"me@example.com","duration":"4h"}` {
		t.Errorf("update body = %s", s.body)
	}

	c, s = serve(t, 204, "")
	if err := c.End(context.Background(), "rd_1"); err != nil {
		t.Fatal(err)
	}
	if s.method != "DELETE" || s.path != "/api/v1/redirects/rd_1" || s.body != "" {
		t.Errorf("end = %+v", s)
	}
}

func TestErrors(t *testing.T) {
	for _, tc := range []struct {
		status          int
		body            string
		message, reason string
	}{
		{409, `{"error":"project knop already has a redirect","id":"rd_1"}`, "project knop already has a redirect", ""},
		{503, `{"error":"redirect not created: state storage (Dragonfly) unavailable","reason":"dial tcp: refused"}`,
			"redirect not created: state storage (Dragonfly) unavailable", "dial tcp: refused"},
		{404, `{"error":"redirect not found"}`, "redirect not found", ""},
		{502, `<html>bad gateway</html>`, "", ""},
	} {
		c, _ := serve(t, tc.status, tc.body)
		_, err := c.Get(context.Background(), "rd_1")
		e, ok := errors.AsType[*Error](err)
		if !ok || e.Status != tc.status || e.Message != tc.message || e.Reason != tc.reason {
			t.Errorf("%d: err = %#v", tc.status, err)
		}
	}
}
