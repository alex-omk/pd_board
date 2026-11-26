// Package pagerduty is a small read-only client for the PagerDuty REST API v2.
package pagerduty

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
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
	Statuses []string
	TeamIDs  []string
	SortBy   string // e.g. "created_at:desc"
	// DateRangeAll ignores since/until. Without it PagerDuty only returns
	// incidents from the last month, which would hide old open incidents.
	DateRangeAll bool
}

func (o ListIncidentsOptions) values() url.Values {
	q := url.Values{}
	for _, s := range o.Statuses {
		q.Add("statuses[]", s)
	}
	for _, t := range o.TeamIDs {
		q.Add("team_ids[]", t)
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
	Total     int        `json:"total"`
}

// parallelPages is how many incident pages are fetched at once.
const parallelPages = 6

// ListIncidents fetches every incident matching opts, following pagination.
func (c *Client) ListIncidents(ctx context.Context, opts ListIncidentsOptions) ([]Incident, error) {
	fetch := func(offset int, total bool) (listIncidentsResponse, error) {
		q := opts.values()
		q.Set("limit", strconv.Itoa(pageLimit))
		q.Set("offset", strconv.Itoa(offset))
		if total {
			q.Set("total", "true")
		}
		var page listIncidentsResponse
		err := c.get(ctx, "/incidents", q, &page)
		return page, err
	}
	// The first page also says how many there are; the rest is fetched a
	// few pages at a time (thousands of incidents would take a minute one
	// page after another).
	first, err := fetch(0, true)
	if err != nil {
		return nil, err
	}
	if !first.More || len(first.Incidents) == 0 {
		return first.Incidents, nil
	}
	total := first.Total
	if total <= 0 { // no total: one page after another
		all := first.Incidents
		for offset := pageLimit; ; offset += pageLimit {
			if offset+pageLimit > offsetWindow {
				return nil, fmt.Errorf("pagerduty: more than %d incidents match; narrow the filters", offsetWindow)
			}
			page, err := fetch(offset, false)
			if err != nil {
				return nil, err
			}
			all = append(all, page.Incidents...)
			if !page.More || len(page.Incidents) == 0 {
				return all, nil
			}
		}
	}
	if total > offsetWindow {
		return nil, fmt.Errorf("pagerduty: %d incidents match, more than %d; narrow the filters", total, offsetWindow)
	}
	pages := (total + pageLimit - 1) / pageLimit
	results := make([][]Incident, pages)
	results[0] = first.Incidents
	errs := make([]error, pages)
	sem := make(chan struct{}, parallelPages)
	var wg sync.WaitGroup
	for i := 1; i < pages; i++ {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			page, err := fetch(i*pageLimit, false)
			results[i], errs[i] = page.Incidents, err
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	// Incidents created during the fetch shift the pages: drop duplicates.
	seen := make(map[string]bool, total)
	all := make([]Incident, 0, total)
	for _, page := range results {
		for _, inc := range page {
			if !seen[inc.ID] {
				seen[inc.ID] = true
				all = append(all, inc)
			}
		}
	}
	return all, nil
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
// and returns the updated incident. A user token (API or OAuth) acts as its
// user; for OAuth tokens the user's email goes in From. Note: setting a
// resolved incident to acknowledged or triggered reopens it.
func (c *Client) SetIncidentStatus(ctx context.Context, id, status string) (Incident, error) {
	return c.updateIncident(ctx, id, map[string]any{"status": status})
}

// Reassignment is who an incident is given to: people, or an escalation
// policy (whose first level is then paged).
type Reassignment struct {
	UserIDs  []string
	PolicyID string
}

// ReassignIncident gives an incident to the people or the escalation policy
// in to and returns the updated incident. PagerDuty triggers it again and
// notifies the new assignees.
func (c *Client) ReassignIncident(ctx context.Context, id string, to Reassignment) (Incident, error) {
	fields := map[string]any{}
	if to.PolicyID != "" {
		fields["escalation_policy"] = map[string]string{"id": to.PolicyID, "type": "escalation_policy_reference"}
	} else {
		assignments := make([]map[string]any, 0, len(to.UserIDs))
		for _, u := range to.UserIDs {
			assignments = append(assignments, map[string]any{"assignee": map[string]string{"id": u, "type": "user_reference"}})
		}
		fields["assignments"] = assignments
	}
	return c.updateIncident(ctx, id, fields)
}

// MaxSnooze is the longest snooze PagerDuty accepts.
const MaxSnooze = 7 * 24 * time.Hour

// SnoozeIncident keeps an acknowledged incident acknowledged for d (whole
// seconds, up to MaxSnooze); then PagerDuty triggers it again. Sending it
// twice just sets the timer again, so retries are safe.
func (c *Client) SnoozeIncident(ctx context.Context, id string, d time.Duration) (Incident, error) {
	var resp struct {
		Incident Incident `json:"incident"`
	}
	in := map[string]int64{"duration": int64(d / time.Second)}
	err := c.do(ctx, http.MethodPost, "/incidents/"+url.PathEscape(id)+"/snooze", nil, in, c.actingAs(), &resp)
	return resp.Incident, err
}

// updateIncident changes the given fields of an incident.
func (c *Client) updateIncident(ctx context.Context, id string, fields map[string]any) (Incident, error) {
	fields["type"] = "incident_reference"
	var resp struct {
		Incident Incident `json:"incident"`
	}
	err := c.do(ctx, http.MethodPut, "/incidents/"+url.PathEscape(id), nil, map[string]any{"incident": fields}, c.actingAs(), &resp)
	return resp.Incident, err
}

// actingAs is the From header of changes. A user token (API or OAuth) acts
// as its user; for OAuth tokens the user's email goes in From.
func (c *Client) actingAs() http.Header {
	if c.email != "" { // OAuth: acting as the signed-in user
		return http.Header{"From": {c.email}}
	}
	return nil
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

// maxListed caps lists that are only shown, not processed (schedules).
const maxListed = 500

// ListSchedules returns the on-call schedules of the given teams (all
// schedules the credential can see when teamIDs is empty), up to 500.
func (c *Client) ListSchedules(ctx context.Context, teamIDs []string) ([]Schedule, error) {
	var all []Schedule
	for offset := 0; offset < maxListed; offset += pageLimit {
		q := url.Values{"limit": {strconv.Itoa(pageLimit)}, "offset": {strconv.Itoa(offset)}}
		for _, t := range teamIDs {
			q.Add("team_ids[]", t)
		}
		var page struct {
			Schedules []Schedule `json:"schedules"`
			More      bool       `json:"more"`
		}
		if err := c.get(ctx, "/schedules", q, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Schedules...)
		if !page.More {
			break
		}
	}
	return all, nil
}

// ListOnCalls returns the on-call stretches of the given schedules and/or
// escalation policies that overlap [since, until] (PagerDuty allows up to 90
// days into the future).
func (c *Client) ListOnCalls(ctx context.Context, scheduleIDs, policyIDs []string, since, until time.Time) ([]OnCall, error) {
	var all []OnCall
	for offset := 0; ; offset += pageLimit {
		if offset+pageLimit > offsetWindow {
			return nil, fmt.Errorf("pagerduty: more than %d on-calls match", offsetWindow)
		}
		q := url.Values{
			"limit":     {strconv.Itoa(pageLimit)},
			"offset":    {strconv.Itoa(offset)},
			"since":     {since.UTC().Format(time.RFC3339)},
			"until":     {until.UTC().Format(time.RFC3339)},
			"time_zone": {"UTC"},
		}
		for _, id := range scheduleIDs {
			q.Add("schedule_ids[]", id)
		}
		for _, id := range policyIDs {
			q.Add("escalation_policy_ids[]", id)
		}
		var page struct {
			OnCalls []OnCall `json:"oncalls"`
			More    bool     `json:"more"`
		}
		if err := c.get(ctx, "/oncalls", q, &page); err != nil {
			return nil, err
		}
		all = append(all, page.OnCalls...)
		if !page.More {
			return all, nil
		}
	}
}

// ListEscalationPolicies returns the escalation policies of the given teams
// (all the credential can see when teamIDs is empty), up to 500.
func (c *Client) ListEscalationPolicies(ctx context.Context, teamIDs []string) ([]EscalationPolicy, error) {
	var all []EscalationPolicy
	for offset := 0; offset < maxListed; offset += pageLimit {
		q := url.Values{"limit": {strconv.Itoa(pageLimit)}, "offset": {strconv.Itoa(offset)}}
		for _, t := range teamIDs {
			q.Add("team_ids[]", t)
		}
		var page struct {
			EscalationPolicies []EscalationPolicy `json:"escalation_policies"`
			More               bool               `json:"more"`
		}
		if err := c.get(ctx, "/escalation_policies", q, &page); err != nil {
			return nil, err
		}
		all = append(all, page.EscalationPolicies...)
		if !page.More {
			break
		}
	}
	return all, nil
}

// Service is a PagerDuty service; only what the board needs.
type Service struct {
	ID               string    `json:"id"`
	Name             string    `json:"name"`
	EscalationPolicy Reference `json:"escalation_policy"`
}

// ListServices returns the services of the given teams, up to 500.
func (c *Client) ListServices(ctx context.Context, teamIDs []string) ([]Service, error) {
	var all []Service
	for offset := 0; offset < maxListed; offset += pageLimit {
		q := url.Values{"limit": {strconv.Itoa(pageLimit)}, "offset": {strconv.Itoa(offset)}}
		for _, t := range teamIDs {
			q.Add("team_ids[]", t)
		}
		var page struct {
			Services []Service `json:"services"`
			More     bool      `json:"more"`
		}
		if err := c.get(ctx, "/services", q, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Services...)
		if !page.More {
			break
		}
	}
	return all, nil
}

// ListTeams returns the teams the credential can see, up to 500.
func (c *Client) ListTeams(ctx context.Context) ([]Team, error) {
	var all []Team
	for offset := 0; offset < maxListed; offset += pageLimit {
		q := url.Values{"limit": {strconv.Itoa(pageLimit)}, "offset": {strconv.Itoa(offset)}}
		var page struct {
			Teams []Team `json:"teams"`
			More  bool   `json:"more"`
		}
		if err := c.get(ctx, "/teams", q, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Teams...)
		if !page.More {
			break
		}
	}
	return all, nil
}

// ListUsers returns the users of the given teams (all users the credential
// can see when teamIDs is empty), up to 500.
func (c *Client) ListUsers(ctx context.Context, teamIDs []string) ([]User, error) {
	var all []User
	for offset := 0; offset < maxListed; offset += pageLimit {
		q := url.Values{"limit": {strconv.Itoa(pageLimit)}, "offset": {strconv.Itoa(offset)}}
		for _, t := range teamIDs {
			q.Add("team_ids[]", t)
		}
		var page struct {
			Users []User `json:"users"`
			More  bool   `json:"more"`
		}
		if err := c.get(ctx, "/users", q, &page); err != nil {
			return nil, err
		}
		all = append(all, page.Users...)
		if !page.More {
			break
		}
	}
	return all, nil
}

// searchLimit is how many users a search returns.
const searchLimit = 25

// SearchUsers returns the first users whose name or email matches query.
func (c *Client) SearchUsers(ctx context.Context, query string) ([]User, error) {
	var page struct {
		Users []User `json:"users"`
	}
	err := c.get(ctx, "/users", url.Values{"query": {query}, "limit": {strconv.Itoa(searchLimit)}}, &page)
	return page.Users, err
}

// Me is the user a token belongs to, with their teams.
type Me struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Teams []Team `json:"teams"`
}

// Me returns the user the token belongs to. Account-level API keys have no
// user: PagerDuty answers with an error.
func (c *Client) Me(ctx context.Context) (Me, error) {
	var out struct {
		User Me `json:"user"`
	}
	if err := c.get(ctx, "/users/me", url.Values{"include[]": {"teams"}}, &out); err != nil {
		return Me{}, err
	}
	return out.User, nil
}
