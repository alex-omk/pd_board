// Package redirector is a client for the pd-redirector API (/api/v1): it
// sends a project's alerts to another person until a set time. The API
// token stays on the server; the board's pages never see it.
package redirector

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Redirect sends one project's alerts to Email until Until. A project has at
// most one; it goes away by itself after Until. UpdatedAt and UpdatedBy equal
// CreatedAt and CreatedBy until the first change.
type Redirect struct {
	ID        string    `json:"id"`
	Project   string    `json:"project"`
	Email     string    `json:"email"`
	Until     time.Time `json:"until"`
	CreatedAt time.Time `json:"created_at"`
	CreatedBy string    `json:"created_by"`
	UpdatedAt time.Time `json:"updated_at"`
	UpdatedBy string    `json:"updated_by"`
}

// Changed says whether the redirect was changed after it was created.
func (rd Redirect) Changed() bool {
	return !rd.UpdatedAt.IsZero() && !rd.UpdatedAt.Equal(rd.CreatedAt)
}

// Project is a project pd-redirector has seen events for, with its active
// redirect, if any.
type Project struct {
	Name      string     `json:"name"`
	FirstSeen *time.Time `json:"first_seen,omitempty"`
	LastSeen  *time.Time `json:"last_seen,omitempty"`
	Events    int        `json:"events"`
	Redirect  *Redirect  `json:"redirect"`
}

// Change is who gets the alerts and the end of a new redirect, or what to
// change in one: empty fields stay as they are. The end is Until or
// Duration, never both.
type Change struct {
	Email    string
	Until    time.Time
	Duration string // Go format: 2h, 90m, 1h30m
}

// createBody and updateBody are the JSON pd-redirector takes: it answers 400
// to any field it doesn't expect, so each call has its own.
type createBody struct {
	Project   string    `json:"project"`
	Email     string    `json:"email"`
	CreatedBy string    `json:"created_by"`
	Until     time.Time `json:"until,omitzero"`
	Duration  string    `json:"duration,omitempty"`
}

type updateBody struct {
	UpdatedBy string    `json:"updated_by"`
	Email     string    `json:"email,omitempty"`
	Until     time.Time `json:"until,omitzero"`
	Duration  string    `json:"duration,omitempty"`
}

// Error is an error answer from pd-redirector.
type Error struct {
	Status  int
	Message string // its "error": what went wrong, fit to show to the user
	Reason  string // its "reason" (503: why the storage is unavailable)
}

func (e *Error) Error() string {
	msg := cmp.Or(e.Message, http.StatusText(e.Status))
	if e.Reason != "" {
		msg += " (" + e.Reason + ")"
	}
	return fmt.Sprintf("pd-redirector: %d %s", e.Status, msg)
}

type Client struct {
	base  string // ends in /api/v1
	token string
	hc    *http.Client
}

// New returns a client for the pd-redirector at baseURL (its address, without
// /api/v1). hc nil = a client with a 10 s timeout.
func New(baseURL, token string, hc *http.Client) *Client {
	if hc == nil {
		hc = &http.Client{Timeout: 10 * time.Second}
	}
	return &Client{base: strings.TrimRight(baseURL, "/") + "/api/v1", token: token, hc: hc}
}

// Projects lists every project, sorted by name, with its active redirect.
func (c *Client) Projects(ctx context.Context) ([]Project, error) {
	var out struct {
		Projects []Project `json:"projects"`
	}
	err := c.do(ctx, http.MethodGet, "/projects", nil, &out)
	return out.Projects, err
}

// Get returns one redirect; a missing one is an *Error with Status 404.
func (c *Client) Get(ctx context.Context, id string) (Redirect, error) {
	var rd Redirect
	err := c.do(ctx, http.MethodGet, "/redirects/"+url.PathEscape(id), nil, &rd)
	return rd, err
}

// Create starts a redirect of project's alerts; by is the email of the
// PagerDuty user who creates it. A project that already has one answers 409.
func (c *Client) Create(ctx context.Context, project string, ch Change, by string) (Redirect, error) {
	var rd Redirect
	body := createBody{Project: project, Email: ch.Email, CreatedBy: by, Until: wireTime(ch.Until), Duration: ch.Duration}
	err := c.do(ctx, http.MethodPost, "/redirects", body, &rd)
	return rd, err
}

// Update changes a redirect's Email and/or end; by is the email of the
// PagerDuty user who changes it.
func (c *Client) Update(ctx context.Context, id string, ch Change, by string) (Redirect, error) {
	var rd Redirect
	body := updateBody{UpdatedBy: by, Email: ch.Email, Until: wireTime(ch.Until), Duration: ch.Duration}
	err := c.do(ctx, http.MethodPatch, "/redirects/"+url.PathEscape(id), body, &rd)
	return rd, err
}

// End ends a redirect now: the project's alerts go to on-call again.
func (c *Client) End(ctx context.Context, id string) error {
	return c.do(ctx, http.MethodDelete, "/redirects/"+url.PathEscape(id), nil, nil)
}

// wireTime puts a time the way the API takes it: UTC, whole seconds.
func wireTime(t time.Time) time.Time {
	if t.IsZero() {
		return t
	}
	return t.UTC().Truncate(time.Second)
}

func (c *Client) do(ctx context.Context, method, path string, in, out any) error {
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return fmt.Errorf("pd-redirector: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return fmt.Errorf("pd-redirector: read answer: %w", err)
	}
	if resp.StatusCode >= 300 {
		e := &Error{Status: resp.StatusCode}
		var msg struct{ Error, Reason string }
		if json.Unmarshal(data, &msg) == nil {
			e.Message, e.Reason = msg.Error, msg.Reason
		}
		return e
	}
	if out == nil || resp.StatusCode == http.StatusNoContent {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("pd-redirector: %s %s: %w", method, path, err)
	}
	return nil
}
