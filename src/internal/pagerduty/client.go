// Package pagerduty is a small read-only client for the PagerDuty REST API v2.
package pagerduty

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"pdboard/internal/metrics"
)

const (
	acceptHeader = "application/vnd.pagerduty+json;version=2"
	pageLimit    = 100   // max page size allowed by the API
	offsetWindow = 10000 // offset+limit may not exceed this
	maxRetryWait = 60 * time.Second
)

type Client struct {
	baseURL    string
	token      string
	bearer     bool   // token is a user OAuth access token, not an API key
	email      string // OAuth user's email, sent as From on changes
	hc         *http.Client
	maxRetries int
	sleep      func(context.Context, time.Duration) error
}

func NewClient(baseURL, token string, hc *http.Client) *Client {
	if hc == nil {
		hc = &http.Client{Timeout: 30 * time.Second}
	}
	return &Client{
		baseURL:    strings.TrimRight(baseURL, "/"),
		token:      token,
		hc:         hc,
		maxRetries: 4,
		sleep:      sleepCtx,
	}
}

// NewUserClient makes a client that acts as a PagerDuty user signed in via
// OAuth: the access token goes in "Authorization: Bearer", and the user's
// email in From on changes.
func NewUserClient(baseURL, accessToken, email string, hc *http.Client) *Client {
	c := NewClient(baseURL, accessToken, hc)
	c.bearer, c.email = true, email
	return c
}

// CheckAccess makes one cheap read to see whether PagerDuty accepts the
// token and lets it read incidents.
func (c *Client) CheckAccess(ctx context.Context) error {
	var out struct{}
	return c.get(ctx, "/incidents", url.Values{"limit": {"1"}}, &out)
}

// APIError is a non-2xx response from PagerDuty.
type APIError struct {
	StatusCode int
	Code       int
	Message    string
	Errors     []string
}

func (e *APIError) Error() string {
	msg := fmt.Sprintf("pagerduty: HTTP %d", e.StatusCode)
	if e.Message != "" {
		msg += ": " + e.Message
	}
	if e.Code != 0 {
		msg += fmt.Sprintf(" (code %d)", e.Code)
	}
	if len(e.Errors) > 0 {
		msg += ": " + strings.Join(e.Errors, "; ")
	}
	return msg
}

type ListIncidentsOptions struct {
	Statuses   []string
	Urgencies  []string
	TeamIDs    []string
	ServiceIDs []string
	SortBy     string // e.g. "created_at:desc"
	// DateRangeAll ignores since/until. Without it PagerDuty only returns
	// incidents from the last month, which would hide old open incidents.
	DateRangeAll bool
}

func (o ListIncidentsOptions) values() url.Values {
	q := url.Values{}
	for _, s := range o.Statuses {
		q.Add("statuses[]", s)
	}
	for _, u := range o.Urgencies {
		q.Add("urgencies[]", u)
	}
	for _, t := range o.TeamIDs {
		q.Add("team_ids[]", t)
	}
	for _, s := range o.ServiceIDs {
		q.Add("service_ids[]", s)
	}
	if o.SortBy != "" {
		q.Set("sort_by", o.SortBy)
	}
	if o.DateRangeAll {
		q.Set("date_range", "all")
	}
	return q
}

type listIncidentsResponse struct {
	Incidents []Incident `json:"incidents"`
	More      bool       `json:"more"`
}

// ListIncidents fetches every incident matching opts, following pagination.
func (c *Client) ListIncidents(ctx context.Context, opts ListIncidentsOptions) ([]Incident, error) {
	var all []Incident
	for offset := 0; ; offset += pageLimit {
		if offset+pageLimit > offsetWindow {
			return nil, fmt.Errorf("pagerduty: more than %d incidents match; narrow the filters", offsetWindow)
		}
		q := opts.values()
		q.Set("limit", strconv.Itoa(pageLimit))
		q.Set("offset", strconv.Itoa(offset))

		var page listIncidentsResponse
		if err := c.get(ctx, "/incidents", q, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Incidents...)
		if !page.More || len(page.Incidents) == 0 {
			return all, nil
		}
	}
}

// GetIncident fetches a single incident by ID.
func (c *Client) GetIncident(ctx context.Context, id string) (Incident, error) {
	var resp struct {
		Incident Incident `json:"incident"`
	}
	err := c.get(ctx, "/incidents/"+url.PathEscape(id), nil, &resp)
	return resp.Incident, err
}

// ListIncidentAlerts returns the first page (up to 100, newest first) of an
// incident's alerts; more reports whether further alerts exist.
func (c *Client) ListIncidentAlerts(ctx context.Context, id string) (alerts []Alert, more bool, err error) {
	q := url.Values{"limit": {strconv.Itoa(pageLimit)}, "sort_by": {"created_at:desc"}}
	var resp struct {
		Alerts []Alert `json:"alerts"`
		More   bool    `json:"more"`
	}
	err = c.get(ctx, "/incidents/"+url.PathEscape(id)+"/alerts", q, &resp)
	return resp.Alerts, resp.More, err
}

// ListIncidentNotes returns all notes of an incident (the endpoint is not paginated).
func (c *Client) ListIncidentNotes(ctx context.Context, id string) ([]Note, error) {
	var resp struct {
		Notes []Note `json:"notes"`
	}
	err := c.get(ctx, "/incidents/"+url.PathEscape(id)+"/notes", nil, &resp)
	return resp.Notes, err
}

// ListIncidentLogEntries returns the first page (up to 100) of the incident
// timeline. With overview set, PagerDuty returns only the important changes.
func (c *Client) ListIncidentLogEntries(ctx context.Context, id string, overview bool) (entries []LogEntry, more bool, err error) {
	q := url.Values{"limit": {strconv.Itoa(pageLimit)}, "is_overview": {strconv.FormatBool(overview)}}
	var resp struct {
		LogEntries []LogEntry `json:"log_entries"`
		More       bool       `json:"more"`
	}
	err = c.get(ctx, "/incidents/"+url.PathEscape(id)+"/log_entries", q, &resp)
	return resp.LogEntries, resp.More, err
}

// SetIncidentStatus changes an incident's status (acknowledged or resolved)
// and returns the updated incident. With a user API token PagerDuty takes the
// user from the token, so fromEmail may be empty; an account-level key needs
// it (From header). Note: setting a resolved incident to acknowledged or
// triggered reopens it.
func (c *Client) SetIncidentStatus(ctx context.Context, id, status, fromEmail string) (Incident, error) {
	body := map[string]any{"incident": map[string]string{"type": "incident_reference", "status": status}}
	var resp struct {
		Incident Incident `json:"incident"`
	}
	if c.email != "" {
		fromEmail = c.email // acting as the signed-in user
	}
	var extra http.Header
	if fromEmail != "" {
		extra = http.Header{"From": {fromEmail}}
	}
	err := c.do(ctx, http.MethodPut, "/incidents/"+url.PathEscape(id), nil, body, extra, &resp)
	return resp.Incident, err
}

func (c *Client) get(ctx context.Context, path string, q url.Values, out any) error {
	return c.do(ctx, http.MethodGet, path, q, nil, nil, out)
}

// do sends a request with retries on 429/5xx and network errors. Only use it
// for idempotent operations.
func (c *Client) do(ctx context.Context, method, path string, q url.Values, in any, extra http.Header, out any) error {
	u := c.baseURL + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	var payload []byte
	if in != nil {
		var err error
		if payload, err = json.Marshal(in); err != nil {
			return err
		}
	}

	for attempt := 0; ; attempt++ {
		var body io.Reader
		if payload != nil {
			body = bytes.NewReader(payload)
		}
		req, err := http.NewRequestWithContext(ctx, method, u, body)
		if err != nil {
			return err
		}
		if c.bearer {
			req.Header.Set("Authorization", "Bearer "+c.token)
		} else {
			req.Header.Set("Authorization", "Token token="+c.token)
		}
		req.Header.Set("Accept", acceptHeader)
		req.Header.Set("Content-Type", "application/json")
		for k, vs := range extra {
			for _, v := range vs {
				req.Header.Add(k, v)
			}
		}

		start := time.Now()
		resp, err := c.hc.Do(req)
		status := 0
		if err == nil {
			status = resp.StatusCode
		}
		metrics.PagerDutyRequest(method, path, status, time.Since(start))
		if err != nil {
			if ctx.Err() != nil || attempt >= c.maxRetries {
				return fmt.Errorf("pagerduty: %s %s: %w", method, path, err)
			}
			if err := c.sleep(ctx, backoff(attempt)); err != nil {
				return err
			}
			continue
		}

		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			defer resp.Body.Close()
			if out == nil {
				return nil
			}
			if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
				return fmt.Errorf("pagerduty: decode %s: %w", path, err)
			}
			return nil
		}

		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		resp.Body.Close()

		if retryable(resp.StatusCode) && attempt < c.maxRetries {
			if err := c.sleep(ctx, retryDelay(resp.Header, attempt)); err != nil {
				return err
			}
			continue
		}
		return parseAPIError(resp.StatusCode, respBody)
	}
}

func retryable(code int) bool {
	switch code {
	case http.StatusTooManyRequests, http.StatusInternalServerError, http.StatusBadGateway,
		http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

// retryDelay honours PagerDuty's ratelimit-reset header (seconds) when present,
// otherwise falls back to exponential backoff.
func retryDelay(h http.Header, attempt int) time.Duration {
	if s, err := strconv.Atoi(strings.TrimSpace(h.Get("Ratelimit-Reset"))); err == nil && s > 0 {
		return min(time.Duration(s)*time.Second, maxRetryWait)
	}
	return backoff(attempt)
}

func backoff(attempt int) time.Duration {
	return min(time.Second<<attempt, 30*time.Second)
}

func parseAPIError(status int, body []byte) error {
	apiErr := &APIError{StatusCode: status}
	var env struct {
		Error struct {
			Code    int      `json:"code"`
			Message string   `json:"message"`
			Errors  []string `json:"errors"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &env) == nil {
		apiErr.Code = env.Error.Code
		apiErr.Message = env.Error.Message
		apiErr.Errors = env.Error.Errors
	}
	if apiErr.Message == "" {
		apiErr.Message = http.StatusText(status)
	}
	return apiErr
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
