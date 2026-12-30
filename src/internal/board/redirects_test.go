package board

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"pdboard/internal/pagerduty"
	"pdboard/internal/redirector"
)

// fakeRedirector is pd-redirector in memory.
type fakeRedirector struct {
	mu       sync.Mutex
	projects []redirector.Project
	err      error // every call fails with it
	listed   int
	created  []created
	updated  map[string]redirector.Change
	by       []string // created_by and updated_by, in order
	ended    []string
}

type created struct {
	project string
	ch      redirector.Change
}

func (f *fakeRedirector) Projects(context.Context) ([]redirector.Project, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listed++
	return f.projects, f.err
}

func (f *fakeRedirector) Get(_ context.Context, id string) (redirector.Redirect, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return redirector.Redirect{}, f.err
	}
	for _, p := range f.projects {
		if p.Redirect != nil && p.Redirect.ID == id {
			return *p.Redirect, nil
		}
	}
	return redirector.Redirect{}, &redirector.Error{Status: 404, Message: "redirect not found"}
}

func (f *fakeRedirector) Create(_ context.Context, project string, ch redirector.Change, by string) (redirector.Redirect, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.created = append(f.created, created{project, ch})
	f.by = append(f.by, by)
	if f.err != nil {
		return redirector.Redirect{}, f.err
	}
	rd := &redirector.Redirect{ID: "rd_new", Project: project, Email: ch.Email, Until: ch.Until,
		CreatedAt: now, CreatedBy: by, UpdatedAt: now, UpdatedBy: by}
	f.projects = append(f.projects, redirector.Project{Name: project, Redirect: rd})
	return *rd, nil
}

func (f *fakeRedirector) Update(_ context.Context, id string, ch redirector.Change, by string) (redirector.Redirect, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.updated == nil {
		f.updated = map[string]redirector.Change{}
	}
	f.updated[id] = ch
	f.by = append(f.by, by)
	rd := redirector.Redirect{ID: id}
	for _, p := range f.projects {
		if p.Redirect != nil && p.Redirect.ID == id {
			rd = *p.Redirect
			rd.Email = cmp.Or(ch.Email, rd.Email)
		}
	}
	return rd, f.err
}

func (f *fakeRedirector) End(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ended = append(f.ended, id)
	if f.err != nil {
		return f.err
	}
	for i, p := range f.projects {
		if p.Redirect != nil && p.Redirect.ID == id {
			f.projects[i].Redirect = nil
		}
	}
	return nil
}

// redirectBoard acts as the PagerDuty user me@example.com.
func redirectBoard(t *testing.T, f *fakeRedirector) *Server {
	t.Helper()
	srv, _ := newBoard(t, Snapshot{Incidents: sample(), UpdatedAt: now}, &fakeFetcher{})
	srv.Redirects = NewRedirects(f)
	srv.Teams = NewTeamsCache(fakeTeams{meID: "U9", email: "me@example.com"})
	return srv
}

func sampleRedirects() *fakeRedirector {
	return &fakeRedirector{projects: []redirector.Project{
		{Name: "api"},
		{Name: "knop", Redirect: &redirector.Redirect{ID: "rd_64af9ddf35", Project: "knop", Email: "taras@example.com",
			Until: now.Add(21 * time.Hour), CreatedAt: now.Add(-time.Hour), CreatedBy: "olena@example.com",
			UpdatedAt: now.Add(-time.Hour), UpdatedBy: "olena@example.com"}},
		{Name: "old", Redirect: &redirector.Redirect{ID: "rd_gone", Project: "old", Email: "gone@example.com",
			Until: now.Add(-time.Minute)}},
	}}
}

// The card sits above On call now: every project in the form, the active
// redirects under it in the user's zone (Kyiv), run-out ones left out.
func TestRedirectsCard(t *testing.T) {
	srv := redirectBoard(t, sampleRedirects())
	_, html := do(srv, httptest.NewRequest(http.MethodGet, "/", nil))
	for _, want := range []string{
		`<div class="layout with-side">`,
		`<section class="side-card" data-panel="redirects">`,
		`<option>api</option><option>knop</option><option>old</option>`,
		`data-redirect="rd_64af9ddf35"`,
		`<b>knop</b> → taras@example.com`,
		`until Fri 11:00 · in 21h 0m`, // 09:00 UTC = 11:00 in Kyiv, tomorrow
	} {
		if !strings.Contains(html, want) {
			t.Errorf("page lacks %s", want)
		}
	}
	if strings.Contains(html, "rd_gone") {
		t.Error("a redirect that ran out must not be listed")
	}

	// GET /redirects renders the card alone (the page swaps in its list).
	rec, frag := do(srv, httptest.NewRequest(http.MethodGet, "/redirects", nil))
	if rec.Code != 200 || !strings.HasPrefix(strings.TrimSpace(frag), `<section class="side-card" data-panel="redirects">`) {
		t.Errorf("GET /redirects = %d %.200s", rec.Code, frag)
	}
}

func TestRedirectsCardFolds(t *testing.T) {
	srv := redirectBoard(t, sampleRedirects())
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.Header.Set("Cookie", sideCookie+"=oncall.redirects")
	_, html := do(srv, r)
	if !strings.Contains(html, `<section class="side-card closed" data-panel="redirects">`) ||
		!strings.Contains(html, `aria-expanded="false" aria-label="Redirect alerts"`) {
		t.Error("the card must render folded")
	}
}

func TestRedirectsCardHidden(t *testing.T) {
	srv, _ := newBoard(t, Snapshot{Incidents: sample(), UpdatedAt: now}, &fakeFetcher{})
	_, html := do(srv, httptest.NewRequest(http.MethodGet, "/", nil))
	if strings.Contains(html, "Redirect alerts") || strings.Contains(html, "with-side") {
		t.Error("without pd-redirector there is no card and no sidebar")
	}
	for _, r := range []*http.Request{
		httptest.NewRequest(http.MethodGet, "/redirects", nil),
		httptest.NewRequest(http.MethodGet, "/redirects/rd_1", nil),
		postForm("/redirects", url.Values{"project": {"knop"}}),
		postForm("/redirects/rd_1/end", nil),
	} {
		if rec, _ := do(srv, r); rec.Code != http.StatusNotFound {
			t.Errorf("%s %s = %d, want 404", r.Method, r.URL, rec.Code)
		}
	}
}

func TestRedirectsCardError(t *testing.T) {
	srv := redirectBoard(t, &fakeRedirector{err: &redirector.Error{Status: 503,
		Message: "projects not listed: state storage (Dragonfly) unavailable", Reason: "dial tcp: refused"}})
	_, html := do(srv, httptest.NewRequest(http.MethodGet, "/", nil))
	if !strings.Contains(html, "Couldn&#39;t load redirects: projects not listed: state storage (Dragonfly) unavailable") ||
		strings.Contains(html, `class="rd-form"`) || strings.Contains(html, "dial tcp") {
		t.Error("the card must show pd-redirector's error instead of the form")
	}
}

func TestRedirectModal(t *testing.T) {
	srv := redirectBoard(t, sampleRedirects())
	rec, html := do(srv, httptest.NewRequest(http.MethodGet, "/redirects/rd_64af9ddf35", nil))
	for _, want := range []string{
		`<h2 id="incident-title">knop</h2>`,
		`<span class="num">rd_64af9ddf35</span>`,
		`<dt>To</dt><dd>taras@example.com</dd>`,
		`Fri 20 Nov 11:00 <span class="muted">· in 21h 0m</span>`,
		`<dt>Created</dt><dd>Thu 19 Nov 13:00</dd>`,
		`<dt>Created by</dt><dd>olena@example.com</dd>`,
		`data-id="rd_64af9ddf35"`,
		`value="taras@example.com"`,
		`End redirect`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("modal lacks %s", want)
		}
	}
	if rec.Code != 200 {
		t.Errorf("status %d", rec.Code)
	}
	// Not changed yet: Updated would only repeat Created.
	if strings.Contains(html, "Updated") || strings.Contains(html, "rd-warn") {
		t.Errorf("an unchanged redirect has no Updated rows and no warning: %s", html)
	}

	rec, html = do(srv, httptest.NewRequest(http.MethodGet, "/redirects/rd_nope", nil))
	if rec.Code != 404 || !strings.Contains(html, "redirect not found") {
		t.Errorf("missing redirect: %d %s", rec.Code, html)
	}
}

// Once changed, the modal says when and by whom.
func TestRedirectModalChanged(t *testing.T) {
	f := sampleRedirects()
	rd := f.projects[1].Redirect
	rd.UpdatedAt, rd.UpdatedBy = now.Add(-10*time.Minute), "ivan@example.com"
	srv := redirectBoard(t, f)
	_, html := do(srv, httptest.NewRequest(http.MethodGet, "/redirects/rd_64af9ddf35", nil))
	for _, want := range []string{
		`<dt>Created by</dt><dd>olena@example.com</dd>`,
		`<dt>Updated</dt><dd>Thu 19 Nov 13:50</dd>`,
		`<dt>Updated by</dt><dd>ivan@example.com</dd>`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("modal lacks %s", want)
		}
	}
}

func jsonError(t *testing.T, body string) string {
	t.Helper()
	var v struct{ Error string }
	if err := json.Unmarshal([]byte(body), &v); err != nil {
		t.Fatalf("not JSON: %s", body)
	}
	return v.Error
}

// Until is the user's date and time (Kyiv here) and goes out as that moment.
func TestRedirectCreate(t *testing.T) {
	f := sampleRedirects()
	srv := redirectBoard(t, f)
	do(srv, httptest.NewRequest(http.MethodGet, "/", nil)) // cache the list
	listed := f.listed

	rec, body := do(srv, postForm("/redirects", url.Values{"project": {"api"}, "email": {" ivan@example.com "}, "until": {"2026-11-20T09:30"}}))
	if rec.Code != 200 {
		t.Fatalf("create = %d %s", rec.Code, body)
	}
	want := redirector.Change{Email: "ivan@example.com", Until: time.Date(2026, 11, 20, 7, 30, 0, 0, time.UTC)}
	if got := f.created[0]; got.project != "api" || got.ch.Email != want.Email || !got.ch.Until.Equal(want.Until) || got.ch.Duration != "" {
		t.Errorf("sent %+v, want api %+v", got, want)
	}
	// created_by is the PagerDuty user the board acts as.
	if len(f.by) != 1 || f.by[0] != "me@example.com" {
		t.Errorf("created_by = %v", f.by)
	}
	// The list is fetched again at once, so the new one shows.
	if f.listed != listed+1 {
		t.Errorf("list fetched %d times after create, want 1", f.listed-listed)
	}
	if _, frag := do(srv, httptest.NewRequest(http.MethodGet, "/redirects", nil)); !strings.Contains(frag, `data-redirect="rd_new"`) {
		t.Error("the new redirect must be listed")
	}

	rec, _ = do(srv, postForm("/redirects", url.Values{"project": {"api"}, "email": {"ivan@example.com"}, "duration": {"1h30m"}}))
	if got := f.created[1]; rec.Code != 200 || got.ch.Duration != "1h30m" || !got.ch.Until.IsZero() {
		t.Errorf("duration: %d %+v", rec.Code, got)
	}

	for _, tc := range []struct {
		form url.Values
		want string
	}{
		{url.Values{"email": {"a@example.com"}, "duration": {"2h"}}, "Choose a project."},
		{url.Values{"project": {"api"}, "duration": {"2h"}}, "Choose who gets the alerts."},
		{url.Values{"project": {"api"}, "email": {"a@example.com"}}, "Enter how long: 2h, 90m, 1h30m, or a date and time."},
		{url.Values{"project": {"api"}, "email": {"a@example.com"}, "duration": {"2 hours"}}, "How long: use 2h, 90m or 1h30m."},
		{url.Values{"project": {"api"}, "email": {"a@example.com"}, "until": {"tomorrow"}}, "Until: pick a date and time."},
		{url.Values{"project": {"api"}, "email": {"a@example.com"}, "duration": {"2h"}, "until": {"2026-11-20T09:30"}}, "Enter a duration or an end time, not both."},
	} {
		rec, body := do(srv, postForm("/redirects", tc.form))
		if rec.Code != 400 || jsonError(t, body) != tc.want {
			t.Errorf("%v = %d %s, want %q", tc.form, rec.Code, body, tc.want)
		}
	}
	if len(f.created) != 2 {
		t.Errorf("bad input must not reach pd-redirector (%d calls)", len(f.created))
	}
}

// pd-redirector's 400/404/409 and their text reach the page; its 401 must
// not (the page takes 401 as the user's session ending).
func TestRedirectErrors(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
		text   string
	}{
		{&redirector.Error{Status: 409, Message: "project api already has a redirect"}, 409, "project api already has a redirect"},
		{&redirector.Error{Status: 400, Message: "email is not a PagerDuty user"}, 400, "email is not a PagerDuty user"},
		{&redirector.Error{Status: 401, Message: "unauthorized"}, 502, "pd-redirector refused the board's token (REDIRECTOR_TOKEN)."},
		{&redirector.Error{Status: 503, Message: "redirect not created: state storage (Dragonfly) unavailable", Reason: "x"}, 502,
			"redirect not created: state storage (Dragonfly) unavailable"},
		{context.DeadlineExceeded, 502, "pd-redirector didn't answer in time."},
		{errors.New("dial tcp: connection refused"), 502, "couldn't reach pd-redirector."},
	} {
		srv := redirectBoard(t, &fakeRedirector{err: tc.err})
		rec, body := do(srv, postForm("/redirects", url.Values{"project": {"api"}, "email": {"a@example.com"}, "duration": {"2h"}}))
		if rec.Code != tc.status || jsonError(t, body) != tc.text {
			t.Errorf("%v: %d %s, want %d %q", tc.err, rec.Code, body, tc.status, tc.text)
		}
	}
}

// Save sends only what was given; nothing given is an error.
func TestRedirectUpdate(t *testing.T) {
	f := sampleRedirects()
	srv := redirectBoard(t, f)
	rec, body := do(srv, postForm("/redirects/rd_64af9ddf35", url.Values{"email": {"olena@example.com"}}))
	if got := f.updated["rd_64af9ddf35"]; rec.Code != 200 || got != (redirector.Change{Email: "olena@example.com"}) {
		t.Errorf("email: %d %s, sent %+v", rec.Code, body, got)
	}
	rec, _ = do(srv, postForm("/redirects/rd_64af9ddf35", url.Values{"duration": {"4h"}}))
	if got := f.updated["rd_64af9ddf35"]; rec.Code != 200 || got != (redirector.Change{Duration: "4h"}) {
		t.Errorf("duration: %d, sent %+v", rec.Code, got)
	}
	// updated_by is the PagerDuty user the board acts as.
	if !slices.Equal(f.by, []string{"me@example.com", "me@example.com"}) {
		t.Errorf("updated_by = %v", f.by)
	}
	delete(f.updated, "rd_64af9ddf35")
	rec, body = do(srv, postForm("/redirects/rd_64af9ddf35", url.Values{"email": {" "}}))
	if rec.Code != 400 || jsonError(t, body) != "Nothing to change." || len(f.updated) != 0 {
		t.Errorf("nothing: %d %s", rec.Code, body)
	}
}

func TestRedirectEnd(t *testing.T) {
	f := sampleRedirects()
	srv := redirectBoard(t, f)
	do(srv, httptest.NewRequest(http.MethodGet, "/", nil))
	rec, body := do(srv, postForm("/redirects/rd_64af9ddf35/end", nil))
	if rec.Code != 200 || len(f.ended) != 1 || f.ended[0] != "rd_64af9ddf35" {
		t.Fatalf("end = %d %s, ended %v", rec.Code, body, f.ended)
	}
	if _, frag := do(srv, httptest.NewRequest(http.MethodGet, "/redirects", nil)); strings.Contains(frag, "rd_64af9ddf35") {
		t.Error("an ended redirect must leave the list at once")
	}
}

// To picks a PagerDuty user: the selected teams' people, or anyone found by
// a search. People without an email can't get alerts and aren't offered.
func TestRedirectPeople(t *testing.T) {
	srv := redirectBoard(t, sampleRedirects())
	srv.People = NewPeopleCache(&fakePeople{users: []pagerduty.User{
		{ID: "U1", Name: "Taras Shevchuk", Email: "taras@example.com"},
		{ID: "U2", Name: "No Email"},
		{ID: "U3", Name: "anna", Email: "anna@example.com"},
	}})

	_, html := do(srv, httptest.NewRequest(http.MethodGet, "/", nil))
	for _, want := range []string{
		`<button type="button" class="pop-input rd-to"`,
		`<span class="rd-to-text muted">Choose a person</span>`,
		`<input type="hidden" name="email" data-was="">`,
		`<template id="rd-pick-tpl">`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("card lacks %s", want)
		}
	}
	_, modal := do(srv, httptest.NewRequest(http.MethodGet, "/redirects/rd_64af9ddf35", nil))
	if !strings.Contains(modal, `<span class="rd-to-text">taras@example.com</span>`) ||
		!strings.Contains(modal, `<input type="hidden" name="email" value="taras@example.com" data-was="taras@example.com">`) {
		t.Errorf("modal To must be the picker with the current email: %s", modal)
	}

	var got struct {
		Label  string
		People []personOption
	}
	rec, body := do(srv, httptest.NewRequest(http.MethodGet, "/redirects/people", nil))
	json.Unmarshal([]byte(body), &got)
	want := []personOption{{"anna", "anna@example.com"}, {"Taras Shevchuk", "taras@example.com"}}
	if rec.Code != 200 || got.Label != "People" || !slices.Equal(got.People, want) {
		t.Errorf("people = %d %s", rec.Code, body)
	}

	rec, body = do(srv, httptest.NewRequest(http.MethodGet, "/redirects/people?query=fo", nil))
	got.People = nil
	json.Unmarshal([]byte(body), &got)
	if rec.Code != 200 || !slices.Equal(got.People, []personOption{{"Found fo", "found@example.com"}}) {
		t.Errorf("search = %d %s", rec.Code, body)
	}
	if rec, _ := do(srv, httptest.NewRequest(http.MethodGet, "/redirects/people?query=f", nil)); rec.Code != 400 {
		t.Errorf("a 1-character search = %d, want 400", rec.Code)
	}
}

// Without the people list (no PagerDuty client) To stays an email field.
func TestRedirectPeopleUnavailable(t *testing.T) {
	srv := redirectBoard(t, sampleRedirects())
	_, html := do(srv, httptest.NewRequest(http.MethodGet, "/", nil))
	if strings.Contains(html, "rd-to") || strings.Contains(html, "rd-pick-tpl") || !strings.Contains(html, `<input name="email" type="email"`) {
		t.Error("without People, To must be a plain email field")
	}
	if rec, _ := do(srv, httptest.NewRequest(http.MethodGet, "/redirects/people", nil)); rec.Code != http.StatusNotImplemented {
		t.Errorf("/redirects/people = %d, want 501", rec.Code)
	}
}

// An account-level API key has no PagerDuty user (PagerDuty answers
// /users/me with 400): redirects are view-only. The card and the modal say
// so instead of their forms, and the server refuses changes too.
func TestRedirectsViewOnly(t *testing.T) {
	f := sampleRedirects()
	srv := redirectBoard(t, f)
	srv.Teams = NewTeamsCache(fakeTeams{mineErr: &pagerduty.APIError{StatusCode: 400}})

	_, html := do(srv, httptest.NewRequest(http.MethodGet, "/", nil))
	if !strings.Contains(html, `<p class="rd-warn">Creating redirects isn't available: the board is signed in with an account-level API key, which has no PagerDuty user.</p>`) ||
		strings.Contains(html, `class="rd-form"`) || !strings.Contains(html, `data-redirect="rd_64af9ddf35"`) {
		t.Error("the card must warn instead of the form and still list the redirects")
	}
	_, modal := do(srv, httptest.NewRequest(http.MethodGet, "/redirects/rd_64af9ddf35", nil))
	if !strings.Contains(modal, `<p class="rd-warn">Changing or ending redirects isn't available: the board is signed in with an account-level API key, which has no PagerDuty user.</p>`) ||
		strings.Contains(modal, "rd-edit") || strings.Contains(modal, "End redirect") ||
		!strings.Contains(modal, `<dt>Created by</dt><dd>olena@example.com</dd>`) {
		t.Errorf("the modal must show the redirect, a warning, and no form or End: %s", modal)
	}

	for path, form := range map[string]url.Values{
		"/redirects":                   {"project": {"api"}, "email": {"a@example.com"}, "duration": {"2h"}},
		"/redirects/rd_64af9ddf35":     {"duration": {"4h"}},
		"/redirects/rd_64af9ddf35/end": nil,
	} {
		rec, body := do(srv, postForm(path, form))
		if rec.Code != http.StatusForbidden || !strings.Contains(jsonError(t, body), "redirects isn't available: the board is signed in with an account-level API key") {
			t.Errorf("POST %s = %d %s, want 403", path, rec.Code, body)
		}
	}
	if len(f.created) != 0 || len(f.updated) != 0 || len(f.ended) != 0 {
		t.Error("nothing may reach pd-redirector without a PagerDuty user")
	}
}

// PagerDuty didn't answer who the user is: that is no reason to hide the
// form, but nothing is sent without created_by.
func TestRedirectUserUnavailable(t *testing.T) {
	f := sampleRedirects()
	srv := redirectBoard(t, f)
	srv.Teams = NewTeamsCache(fakeTeams{mineErr: &pagerduty.APIError{StatusCode: 503}})

	_, html := do(srv, httptest.NewRequest(http.MethodGet, "/", nil))
	if !strings.Contains(html, `class="rd-form"`) || strings.Contains(html, "rd-warn") {
		t.Error("the form stays when PagerDuty is only unavailable")
	}
	rec, body := do(srv, postForm("/redirects", url.Values{"project": {"api"}, "email": {"a@example.com"}, "duration": {"2h"}}))
	if rec.Code != http.StatusBadGateway || jsonError(t, body) != "Couldn't read your PagerDuty user. Try again." || len(f.created) != 0 {
		t.Errorf("create = %d %s, sent %d", rec.Code, body, len(f.created))
	}
}
