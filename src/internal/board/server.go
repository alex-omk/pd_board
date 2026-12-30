package board

import (
	"bytes"
	"cmp"
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"pdboard/internal/groups"
	"pdboard/internal/pagerduty"
	"pdboard/internal/theme"
)

//go:embed web/templates/*.html web/static/*
var webFS embed.FS

// PagerDuty object IDs are short upper-case alphanumerics, e.g. "Q1ABCD2EFGH3IJ".
var incidentIDRe = regexp.MustCompile(`^[A-Za-z0-9]{1,32}$`)

const (
	detailsTimeout = 20 * time.Second
	actionTimeout  = 20 * time.Second
	refreshTimeout = 30 * time.Second
	// Manual refreshes closer together than this reuse the last result.
	refreshMinAge = 3 * time.Second
)

type SnapshotSource interface {
	Snapshot() Snapshot
	Interval() time.Duration
	RefreshNow(ctx context.Context, minAge time.Duration)
	// Want says a user's page shows these teams (nil = all) and waits,
	// bounded, until the snapshot holds them.
	Want(ctx context.Context, user string, teamIDs []string)
}

type DetailsSource interface {
	Get(ctx context.Context, id string) (Details, error)
}

// Actions changes incidents in PagerDuty; nil hides the Acknowledge, Resolve
// and Reassign buttons.
type Actions interface {
	Acknowledge(ctx context.Context, id string) error
	Resolve(ctx context.Context, id string) error
	Reassign(ctx context.Context, id string, to pagerduty.Reassignment) (pagerduty.Incident, error)
	Snooze(ctx context.Context, id string, d time.Duration) (pagerduty.Incident, error)
}

// Settings are one signed-in user's own board settings: their groups and
// whether groups are shown as tabs or rows. Nothing here is shared.
type Settings interface {
	All() ([]groups.Group, error)
	Add(name, pattern string) (groups.Group, error)
	Update(id, name, pattern string) (groups.Group, error)
	Remove(id string) error
	GroupMode() (string, error)
	SetGroupMode(mode string) error
	TimeZone() (string, error) // IANA name, "" = Auto (the browser's zone)
	SetTimeZone(tz string) error
	PageSize() (int, error) // rows per page: 10, 20 or 50
	SetPageSize(n int) error
	OnCallSchedule() (string, error) // schedule ID in the on-call sidebar, "" = first
	SetOnCallSchedule(id string) error
	Teams() (string, error) // "" (own teams, else all), "all", "mine" or "T1,T2"
	SetTeams(v string) error
	Assignees() (string, error) // "Assigned to" filter (see assignees.go), "" = everyone
	SetAssignees(v string) error
	TabOrder() ([]string, error) // tab keys in the order the user dragged them, nil = default
	SetTabOrder(keys []string) error
}

type Deps struct {
	Snapshots SnapshotSource
	Details   DetailsSource
	// Resolved feeds the board's Resolved side; nil hides Open | Resolved.
	Resolved *ResolvedCache
	// Settings returns the settings of the user making the request.
	Settings func(*http.Request) Settings
	Actions  Actions
	Location *time.Location // zone when the user has none and the browser didn't say
	// OnCall feeds the on-call sidebar; nil hides it.
	OnCall *OnCallCache
	// Teams feeds the team picker; nil shows every incident without a picker.
	Teams *TeamsCache
	// People feeds the Reassign picker; nil (or no Actions) hides Reassign.
	People *PeopleCache
	// Redirects feeds the "Redirect alerts" card; nil hides it.
	Redirects *Redirects
	Version   string // pd_board's version, shown at the bottom; "" = none
	Log       *slog.Logger
	// UserName returns the signed-in user's display name; nil = no sign-in.
	UserName func(*http.Request) string
	// UserKey identifies the signed-in user (which teams they poll for).
	UserKey func(*http.Request) string
}

type Server struct {
	Deps
	tmpl    *template.Template
	now     func() time.Time
	handler http.Handler
}

// pageTemplates are parsed once for the process: every board (one per
// credential) shares them, and executing html/template concurrently is safe.
var pageTemplates = sync.OnceValues(func() (*template.Template, error) {
	funcs := template.FuncMap{
		// rowCtx passes one incident row plus the page to the "incident-row" template.
		"rowCtx": func(r any, p pageData) rowCtx {
			switch r := r.(type) {
			case *rowView:
				return rowCtx{Row: r, Page: p}
			case rowView:
				return rowCtx{Row: &r, Page: p}
			}
			return rowCtx{Page: p}
		},
	}
	return template.New("").Funcs(funcs).ParseFS(webFS, "web/templates/*.html")
})

func NewServer(d Deps) (*Server, error) {
	tmpl, err := pageTemplates()
	if err != nil {
		return nil, err
	}
	s := &Server{Deps: d, tmpl: tmpl, now: time.Now}
	mux := http.NewServeMux()
	for _, rt := range s.routes() {
		mux.HandleFunc(rt.pattern, rt.handler)
	}
	// Rejects cross-site POSTs (CSRF) based on Sec-Fetch-Site / Origin.
	s.handler = http.NewCrossOriginProtection().Handler(mux)
	return s, nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.handler.ServeHTTP(w, r) }

func (s *Server) userKey(r *http.Request) string {
	if s.UserKey == nil {
		return ""
	}
	return s.UserKey(r)
}

type route struct {
	pattern string
	handler http.HandlerFunc
}

// routes are the board's pages and actions. RoutePattern names requests by
// the same patterns (for metrics).
func (s *Server) routes() []route {
	return []route{
		{"GET /{$}", s.handleIndex},
		{"GET /incidents/{id}", s.handleIncident},
		{"POST /refresh", s.handleRefresh},
		{"POST /incidents/bulk", s.handleBulk},
		{"POST /incidents/{id}/acknowledge", s.handleStatus("acknowledge")},
		{"POST /incidents/{id}/resolve", s.handleStatus("resolve")},
		{"POST /incidents/reassign", s.handleReassign},
		{"POST /incidents/snooze", s.handleSnooze},
		{"GET /reassign/options", s.handleReassignOptions},
		{"GET /reassign/search", s.handleReassignSearch},
		{"GET /groups/preview", s.handleGroupPreview},
		{"POST /groups", s.handleGroupCreate},
		{"POST /groups/{id}", s.handleGroupUpdate},
		{"POST /groups/{id}/delete", s.handleGroupDelete},
		{"POST /settings/timezone", s.handleTimeZone},
		{"POST /settings/teams", s.handleTeams},
		{"POST /settings/assignees", s.handleAssignees},
		{"POST /settings/tabs", s.handleTabOrder},
		{"GET /resolved/ready", s.handleResolvedReady},
		{"GET /oncall", s.handleOnCall},
		{"GET /redirects", s.redirectsOn(s.handleRedirects)},
		{"GET /redirects/people", s.redirectsOn(s.handleRedirectPeople)},
		{"GET /redirects/{id}", s.redirectsOn(s.handleRedirect)},
		{"POST /redirects", s.redirectsOn(s.handleRedirectCreate)},
		{"POST /redirects/{id}", s.redirectsOn(s.handleRedirectUpdate)},
		{"POST /redirects/{id}/end", s.redirectsOn(s.handleRedirectEnd)},
	}
}

// routeMux matches requests to the patterns only (handlers do nothing).
var routeMux = func() *http.ServeMux {
	m := http.NewServeMux()
	for _, rt := range (&Server{}).routes() {
		m.HandleFunc(rt.pattern, func(http.ResponseWriter, *http.Request) {})
	}
	return m
}()

// RoutePattern returns the board route pattern a request matches, or "" if
// none (e.g. "GET /incidents/{id}" for GET /incidents/Q1ABC).
func RoutePattern(r *http.Request) string {
	_, pattern := routeMux.Handler(r)
	return pattern
}

// StaticHandler serves the board's CSS/JS at /static/ without a board
// behind it (the login and API key pages need them before any board exists).
func StaticHandler() (http.Handler, error) {
	static, err := fs.Sub(webFS, "web/static")
	if err != nil {
		return nil, err
	}
	return http.StripPrefix("/static/", http.FileServerFS(static)), nil
}

// saveQuerySettings saves what the page's own controls put in the query —
// ?groups=tabs|rows (the switch), ?size=10|20|50 (rows per page) and
// ?sched=<id> (the on-call sidebar's schedule) — and fills in the saved
// group mode and page size when the query has none.
func (s *Server) saveQuerySettings(ctx context.Context, st Settings, q url.Values) {
	mode, err := st.GroupMode()
	if err != nil {
		s.Log.Error("load settings", "err", err)
	}
	if m := q.Get("groups"); m == modeRows || m == modeTabs {
		if m != mode {
			if err := st.SetGroupMode(m); err != nil {
				s.Log.ErrorContext(ctx, "save group mode", "err", err)
			} else {
				s.Log.InfoContext(ctx, "group mode changed", "groups", m)
			}
		}
	} else {
		q.Set("groups", mode)
	}
	if n, err := strconv.Atoi(q.Get("size")); err == nil && slices.Contains(pageSizes, n) {
		if cur, _ := st.PageSize(); cur != n {
			if err := st.SetPageSize(n); err != nil {
				s.Log.ErrorContext(ctx, "save page size", "err", err)
			} else {
				s.Log.InfoContext(ctx, "page size changed", "rows", n)
			}
		}
		q.Del("page") // a new page size starts at page 1
	} else if n, err := st.PageSize(); err == nil {
		q.Set("size", strconv.Itoa(n))
	}
	if id := q.Get("sched"); id != "" && incidentIDRe.MatchString(id) {
		if cur, _ := st.OnCallSchedule(); cur != id {
			if err := st.SetOnCallSchedule(id); err != nil {
				s.Log.ErrorContext(ctx, "save on-call schedule", "err", err)
			} else {
				s.Log.InfoContext(ctx, "on-call schedule changed", "schedule", id)
			}
		}
	}
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	st := s.Settings(r)
	q := r.URL.Query()
	s.saveQuerySettings(r.Context(), st, q)
	gl, err := st.All()
	if err != nil {
		s.Log.Error("load groups", "err", err)
		http.Error(w, "Couldn't load your groups. Try again.", http.StatusInternalServerError)
		return
	}
	if s.Resolved == nil {
		q.Del("view")
	}
	view := parseView(q)
	loc, auto := s.location(r, st)
	// The picker's team list and the incident lists don't depend on each
	// other: fetch them at the same time. The on-call sidebar is loaded by
	// the page afterwards (GET /oncall), so it never delays the table.
	sel, _ := s.teamSelection(r.Context(), st)
	var picker *teamPickerView
	var redirects *redirectsView
	var resolved Snapshot
	var wg sync.WaitGroup
	wg.Go(func() { picker = s.teamPicker(r.Context(), sel) })
	wg.Go(func() { redirects = s.buildRedirects(r, loc) })
	if view.resolved() {
		wg.Go(func() { resolved = s.Resolved.Get(r.Context(), sel.IDs, view.days, resolvedPageWait) })
	}
	s.Snapshots.Want(r.Context(), s.userKey(r), sel.IDs)
	wg.Wait()
	af := s.loadAssigneeFilter(st)
	af.me = s.meID(r.Context()) // cached by the team lookups above
	shown := forTeams(s.Snapshots.Snapshot(), sel.IDs)
	if view.resolved() {
		shown = resolved
	}
	data := buildPage(shown, gl, q, af, s.Snapshots.Interval(), loc, s.now())
	data.ViewSwitch = s.Resolved != nil
	if order, err := st.TabOrder(); err != nil {
		s.Log.Error("load tab order", "err", err)
	} else {
		data.Tabs = inOrder(data.Tabs, func(t tabView) string { return t.Key }, order)
	}
	data.TeamPicker = picker
	data.TZAuto = auto
	// The sidebar comes inline when everything it needs is cached (so the
	// 30 s auto-refresh and tab changes don't make it blink); only the very
	// first time is it loaded separately after the page.
	if v, ok := s.buildOnCall(r.Context(), st, q, data.Self, loc, s.now(), sel.IDs, true); ok {
		if v != nil {
			v.foldPanels(r)
		}
		data.OnCall = v
	} else if s.OnCall != nil {
		oq := url.Values{"base": {data.Self}}
		for _, k := range []string{"cal", "sched"} {
			if v := q.Get(k); v != "" {
				oq.Set(k, v)
			}
		}
		data.OnCallURL = "/oncall?" + oq.Encode()
	}
	data.Redirects = redirects
	data.Version, data.Year = s.Version, s.now().Year()
	data.ActionsEnabled = s.Actions != nil && !view.resolved()
	data.ReassignEnabled = s.reassignEnabled() && !view.resolved()
	if s.UserName != nil {
		data.User = s.UserName(r)
	}
	data.Theme = theme.FromRequest(r)
	s.render(w, http.StatusOK, "index.html", data)
}

// handleOnCall renders the on-call sidebar for the page in ?base= (links
// keep that page) with its ?cal= and ?sched=.
func (s *Server) handleOnCall(w http.ResponseWriter, r *http.Request) {
	st := s.Settings(r)
	q := r.URL.Query()
	loc, _ := s.location(r, st)
	sel, _ := s.teamSelection(r.Context(), st)
	v, _ := s.buildOnCall(r.Context(), st, q, safeBack(q.Get("base")), loc, s.now(), sel.IDs, false)
	if v == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	v.foldPanels(r)
	s.render(w, http.StatusOK, "oncall", v)
}

// tzCookie is set by /static/theme.js to the browser's IANA time zone.
const tzCookie = "pdboard_tz"

var zones sync.Map // IANA name -> *time.Location; only valid names get in

// zoneAliases maps old IANA names that browsers still report to the current
// ones (keep in sync with tzAliases in app.js and theme.js).
var zoneAliases = map[string]string{
	"Europe/Kiev":       "Europe/Kyiv",
	"Europe/Uzhgorod":   "Europe/Kyiv",
	"Europe/Zaporozhye": "Europe/Kyiv",
	"Asia/Calcutta":     "Asia/Kolkata",
	"Asia/Saigon":       "Asia/Ho_Chi_Minh",
	"Asia/Katmandu":     "Asia/Kathmandu",
	"Asia/Rangoon":      "Asia/Yangon",
}

func canonicalZone(name string) string {
	if a, ok := zoneAliases[name]; ok {
		return a
	}
	return name
}

func loadZone(name string) (*time.Location, bool) {
	name = canonicalZone(name)
	if name == "" || name == "Local" {
		return nil, false
	}
	if l, ok := zones.Load(name); ok {
		return l.(*time.Location), true
	}
	l, err := time.LoadLocation(name)
	if err != nil {
		return nil, false
	}
	zones.Store(name, l)
	return l, true
}

// location is the zone to show times in: the one the user picked, else the
// browser's (Auto), else the fallback. auto reports that it isn't picked.
func (s *Server) location(r *http.Request, st Settings) (loc *time.Location, auto bool) {
	tz, err := st.TimeZone()
	if err != nil {
		s.Log.Error("load time zone", "err", err)
	}
	if l, ok := loadZone(tz); ok {
		return l, false
	}
	if c, err := r.Cookie(tzCookie); err == nil {
		if l, ok := loadZone(c.Value); ok {
			return l, true
		}
	}
	if s.Location != nil {
		return s.Location, true
	}
	return time.UTC, true
}

// handleTimeZone saves the user's time zone (tz=<IANA name>, empty = Auto).
func (s *Server) handleTimeZone(w http.ResponseWriter, r *http.Request) {
	tz := canonicalZone(strings.TrimSpace(r.FormValue("tz")))
	if err := s.Settings(r).SetTimeZone(tz); err != nil {
		s.Log.WarnContext(r.Context(), "change time zone", "err", err)
		writeError(w, http.StatusBadRequest, "Couldn't save the time zone: "+err.Error())
		return
	}
	s.Log.InfoContext(r.Context(), "time zone changed", "tz", cmp.Or(tz, "auto"))
	writeJSON(w, http.StatusOK, map[string]string{"tz": tz})
}

// handleGroupPreview tells the Group popup how many open incidents a pattern
// would collect. For a new group the pattern is tried as the last group; with
// group=<id> it replaces that group's pattern in place (earlier groups win).
func (s *Server) handleGroupPreview(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	id := q.Get("group")
	if !groups.ValidID(id) {
		id = "preview"
	}
	draft, err := groups.Draft(id, q.Get("pattern"))
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"error": err.Error()})
		return
	}
	st := s.Settings(r)
	gl, err := st.All()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "Couldn't load your groups"})
		return
	}
	sel, _ := s.teamSelection(r.Context(), st)
	s.Snapshots.Want(r.Context(), s.userKey(r), sel.IDs)
	if i := slices.IndexFunc(gl, func(g groups.Group) bool { return g.ID == id }); i >= 0 {
		gl[i] = draft
	} else {
		gl = append(gl, draft)
	}
	key, n := groupTabKey(draft.ID), 0
	for _, inc := range forTeams(s.Snapshots.Snapshot(), sel.IDs).Incidents {
		if groupOf(inc, gl) == key {
			n++
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"count": n})
}

// handleGroupUpdate changes a group's name and pattern and sends the browser
// to the group's tab.
func (s *Server) handleGroupUpdate(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !groups.ValidID(id) {
		writeError(w, http.StatusBadRequest, "Invalid group ID")
		return
	}
	g, err := s.Settings(r).Update(id, r.FormValue("name"), r.FormValue("pattern"))
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, groups.ErrNotFound) {
			status = http.StatusNotFound
		}
		s.Log.WarnContext(r.Context(), "update group", "id", id, "err", err)
		writeError(w, status, "Couldn't save the group: "+err.Error())
		return
	}
	s.Log.InfoContext(r.Context(), "group updated", "id", g.ID, "name", g.Name, "pattern", g.Pattern)
	sendTo(w, r, groupTarget(r.FormValue("back"), g.ID))
}

// handleGroupCreate adds a group and sends the browser to its new tab,
// keeping the current sort.
func (s *Server) handleGroupCreate(w http.ResponseWriter, r *http.Request) {
	g, err := s.Settings(r).Add(r.FormValue("name"), r.FormValue("pattern"))
	if err != nil {
		s.Log.WarnContext(r.Context(), "create group", "err", err)
		writeError(w, http.StatusBadRequest, "Couldn't create the group: "+err.Error())
		return
	}
	s.Log.InfoContext(r.Context(), "group created", "id", g.ID, "name", g.Name, "pattern", g.Pattern)
	sendTo(w, r, groupTarget(r.FormValue("back"), g.ID))
}

// sendTo sends the browser to target: as {"url": target} to the page's own
// fetch, which goes there itself, else as a redirect.
func sendTo(w http.ResponseWriter, r *http.Request, target string) {
	if wantsJSON(r) {
		writeJSON(w, http.StatusOK, map[string]string{"url": target})
		return
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

// groupTarget is where the browser goes after a group was created or edited:
// its tab in Tabs mode, back to the same page in Rows mode.
func groupTarget(backURL, id string) string {
	back := parseBack(backURL)
	q := back.Query()
	if parseMode(q) == modeRows {
		return back.String()
	}
	key, dir := parseSort(q)
	return pageURL(viewSel{}, groupTabKey(id), key, dir, modeTabs)
}

// handleGroupDelete removes a group; its incidents return to the regular
// tabs. If the deleted group's tab was open, the browser goes to the first one.
func (s *Server) handleGroupDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !groups.ValidID(id) {
		http.Error(w, "invalid group ID", http.StatusBadRequest)
		return
	}
	st := s.Settings(r)
	var g groups.Group // for the log
	if gl, err := st.All(); err == nil {
		if i := slices.IndexFunc(gl, func(g groups.Group) bool { return g.ID == id }); i >= 0 {
			g = gl[i]
		}
	}
	if err := st.Remove(id); err != nil {
		s.Log.ErrorContext(r.Context(), "delete group", "id", id, "err", err)
		http.Error(w, "could not save groups: "+err.Error(), http.StatusInternalServerError)
		return
	}
	s.Log.InfoContext(r.Context(), "group deleted", "id", id, "name", g.Name, "pattern", g.Pattern)
	q := parseBack(r.FormValue("back")).Query()
	if q.Get("tab") == groupTabKey(id) {
		q.Del("tab")
	}
	key, dir := parseSort(q)
	http.Redirect(w, r, pageURL(viewSel{}, cmp.Or(q.Get("tab"), regularTabs[0].key), key, dir, parseMode(q)), http.StatusSeeOther)
}

// handleTabOrder saves the order the user dragged the tabs into. The page
// sends the tabs it has (order=all,high,g-…); the others keep their places.
func (s *Server) handleTabOrder(w http.ResponseWriter, r *http.Request) {
	st := s.Settings(r)
	gl, err := st.All()
	if err != nil {
		s.Log.Error("load groups", "err", err)
		writeError(w, http.StatusInternalServerError, "Couldn't load your groups")
		return
	}
	saved, err := st.TabOrder()
	if err != nil {
		s.Log.Error("load tab order", "err", err)
	}
	all := tabKeys(gl, saved)
	order := newTabOrder(all, strings.Split(r.FormValue("order"), ","))
	if err := st.SetTabOrder(order); err != nil {
		s.Log.ErrorContext(r.Context(), "save tab order", "err", err)
		writeError(w, http.StatusInternalServerError, "Couldn't save the tab order")
		return
	}
	s.Log.InfoContext(r.Context(), "tab order changed", "order", strings.Join(order, ","))
	w.WriteHeader(http.StatusNoContent)
}

// handleRefresh fetches the incidents the page shows from PagerDuty right now.
// JS callers get JSON and reload the page; a plain form post is redirected back.
func (s *Server) handleRefresh(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), refreshTimeout)
	defer cancel()
	var snap Snapshot
	if view := parseView(parseBack(r.FormValue("back")).Query()); view.resolved() && s.Resolved != nil {
		sel, _ := s.teamSelection(ctx, s.Settings(r))
		s.Log.InfoContext(ctx, "refresh clicked", "view", viewResolved, "days", view.days)
		snap = s.Resolved.Refresh(ctx, sel.IDs, view.days, refreshMinAge, resolvedRefreshWait)
	} else {
		s.Log.InfoContext(ctx, "refresh clicked", "view", "open")
		s.Snapshots.RefreshNow(ctx, refreshMinAge)
		snap = s.Snapshots.Snapshot()
	}
	if wantsJSON(r) {
		resp := map[string]string{"updated_at": snap.UpdatedAt.Format(time.RFC3339)}
		status := http.StatusOK
		if snap.Err != nil {
			resp["error"], status = snap.Err.Error(), http.StatusBadGateway
		}
		writeJSON(w, status, resp)
		return
	}
	http.Redirect(w, r, safeBack(r.FormValue("back")), http.StatusSeeOther)
}

// handleStatus acknowledges or resolves an incident in PagerDuty. The board's
// JS posts with Accept: application/json and gets JSON back; a plain form post
// (no JS) is redirected back to the board.
func (s *Server) handleStatus(action string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		asJSON := wantsJSON(r)
		fail := func(status int, msg string) {
			if asJSON {
				writeError(w, status, msg)
				return
			}
			http.Error(w, msg, status)
		}

		id := r.PathValue("id")
		if !incidentIDRe.MatchString(id) {
			fail(http.StatusBadRequest, "Invalid incident ID")
			return
		}
		if s.Actions == nil {
			fail(http.StatusNotImplemented, "Changing incidents is not available")
			return
		}

		ctx, cancel := context.WithTimeout(r.Context(), actionTimeout)
		defer cancel()
		do, newStatus := s.statusAction(action)
		if err := do(ctx, id); err != nil {
			if errors.Is(err, ErrAlreadyResolved) {
				fail(http.StatusConflict, err.Error())
				return
			}
			s.Log.ErrorContext(ctx, action, "id", id, "err", err)
			status := http.StatusBadGateway
			// 401 from PagerDuty means a bad API token, not an expired board
			// session: keep it 502 so the page doesn't send the user to /login.
			if pd := pagerduty.StatusCode(err); pd != 0 && pd < 500 && pd != http.StatusTooManyRequests &&
				pd != http.StatusUnauthorized {
				status = pd
			}
			fail(status, "Couldn't "+action+": "+err.Error())
			return
		}

		if asJSON {
			writeJSON(w, http.StatusOK, map[string]string{"status": newStatus})
			return
		}
		http.Redirect(w, r, safeBack(r.FormValue("back")), http.StatusSeeOther)
	}
}

// maxBulk caps one bulk request (each incident costs PagerDuty 2 API calls).
const maxBulk = 100

type bulkResult struct {
	ID     string `json:"id"`
	Status string `json:"status,omitempty"` // acknowledged or resolved on success
	Note   string `json:"note,omitempty"`   // e.g. "already resolved"
	Error  string `json:"error,omitempty"`
}

// handleBulk acknowledges or resolves several incidents (form fields
// action=acknowledge|resolve and repeated id=...). Each one goes through the
// same checks as the row buttons; results are reported per incident.
func (s *Server) handleBulk(w http.ResponseWriter, r *http.Request) {
	form, ok := s.batchForm(w, r, func(form url.Values) string {
		if a := form.Get("action"); a != "acknowledge" && a != "resolve" {
			return "Unknown action"
		}
		return ""
	})
	if !ok {
		return
	}
	action, ids := form.Get("action"), form["id"]
	do, status := s.statusAction(action)
	results := eachIncident(r.Context(), ids, func(ctx context.Context, id string) bulkResult {
		res := bulkResult{ID: id, Status: status}
		switch err := do(ctx, id); {
		case errors.Is(err, ErrAlreadyResolved):
			res.Status, res.Note = pagerduty.StatusResolved, "already resolved"
		case err != nil:
			res.Status, res.Error = "", err.Error()
		}
		return res
	})
	replyBatch(s, w, r, "bulk "+action, results)
}

// statusAction is the PagerDuty call for "acknowledge" or "resolve" and the
// status it leaves the incident in.
func (s *Server) statusAction(action string) (func(context.Context, string) error, string) {
	if action == "resolve" {
		return s.Actions.Resolve, pagerduty.StatusResolved
	}
	return s.Actions.Acknowledge, pagerduty.StatusAcknowledged
}

// batchForm reads the form of an action on several incidents (repeated id).
// Every such action checks the same things in the same order: the form, that
// incidents can be changed at all, its own check (may be nil; "" = fine),
// then the incidents. On a problem it replies with the error and returns false.
func (s *Server) batchForm(w http.ResponseWriter, r *http.Request, check func(url.Values) string) (url.Values, bool) {
	if err := r.ParseForm(); err != nil {
		writeError(w, http.StatusBadRequest, "Bad request")
		return nil, false
	}
	if s.Actions == nil {
		writeError(w, http.StatusNotImplemented, "Changing incidents is not available")
		return nil, false
	}
	msg := ""
	if check != nil {
		msg = check(r.PostForm)
	}
	if msg == "" {
		msg = checkIDs(r.PostForm["id"])
	}
	if msg != "" {
		writeError(w, http.StatusBadRequest, msg)
		return nil, false
	}
	return r.PostForm, true
}

// batchResult is one incident's result of an action on several incidents.
type batchResult interface{ failed() bool }

func (r bulkResult) failed() bool     { return r.Error != "" }
func (r snoozeResult) failed() bool   { return r.Error != "" }
func (r reassignResult) failed() bool { return r.Error != "" }

// replyBatch logs an action on several incidents with how many failed (and
// attrs), and replies with the results, one per incident.
func replyBatch[R batchResult](s *Server, w http.ResponseWriter, r *http.Request, msg string, results []R, attrs ...any) {
	failed := 0
	for _, res := range results {
		if res.failed() {
			failed++
		}
	}
	s.Log.InfoContext(r.Context(), msg, append([]any{"count", len(results), "failed", failed}, attrs...)...)
	writeJSON(w, http.StatusOK, map[string]any{"results": results})
}

// checkIDs checks the incidents of a bulk request: the error message, or "".
func checkIDs(ids []string) string {
	switch {
	case len(ids) == 0:
		return "No incidents selected"
	case len(ids) > maxBulk:
		return fmt.Sprintf("Select at most %d incidents at a time", maxBulk)
	}
	for _, id := range ids {
		if !incidentIDRe.MatchString(id) {
			return "Invalid incident ID"
		}
	}
	return ""
}

// eachIncident runs do for every incident within 2 minutes, a few at a time
// (far from the rate limit), and returns the results in the order of ids.
func eachIncident[R any](ctx context.Context, ids []string, do func(ctx context.Context, id string) R) []R {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	results := make([]R, len(ids))
	sem := make(chan struct{}, 4)
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			results[i] = do(ctx, id)
		})
	}
	wg.Wait()
	return results
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// writeError replies {"error": msg}, which the page shows as it is.
func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// detached is ctx without its cancellation, limited to d: an answer from
// PagerDuty the user stopped waiting for still lands in the cache.
func detached(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), d)
}

// cmpFold compares names for sorting, ignoring case.
func cmpFold(a, b string) int {
	return strings.Compare(strings.ToLower(a), strings.ToLower(b))
}

// wantsJSON tells the page's own fetches (Accept: application/json) from a
// plain form post, which gets a redirect instead.
func wantsJSON(r *http.Request) bool {
	return strings.Contains(r.Header.Get("Accept"), "application/json")
}

// safeBack only allows redirects to the board itself.
func safeBack(v string) string {
	if v == "/" || strings.HasPrefix(v, "/?") {
		return v
	}
	return "/"
}

// parseBack is safeBack taken apart; a URL that isn't one is the board's "/".
func parseBack(v string) *url.URL {
	u, err := url.Parse(safeBack(v))
	if err != nil {
		return &url.URL{Path: "/"}
	}
	return u
}

// handleIncident returns the HTML fragment shown inside the incident modal.
func (s *Server) handleIncident(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !incidentIDRe.MatchString(id) {
		s.render(w, http.StatusBadRequest, "incident.html", incidentView{ErrorTitle: "Invalid incident ID"})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), detailsTimeout)
	defer cancel()
	d, err := s.Details.Get(ctx, id)
	if err != nil {
		status, title := http.StatusBadGateway, "Could not load incident from PagerDuty"
		if pagerduty.StatusCode(err) == http.StatusNotFound {
			status, title = http.StatusNotFound, "Incident not found"
		}
		s.Log.Error("load incident", "id", id, "err", err)
		s.render(w, status, "incident.html", incidentView{ErrorTitle: title, Error: err.Error()})
		return
	}
	loc, _ := s.location(r, s.Settings(r))
	v := buildIncidentView(d, loc, s.now())
	v.ActionsEnabled = s.Actions != nil
	v.ReassignEnabled = s.reassignEnabled()
	s.render(w, http.StatusOK, "incident.html", v)
}

func (s *Server) render(w http.ResponseWriter, status int, name string, data any) {
	var buf bytes.Buffer
	if err := s.tmpl.ExecuteTemplate(&buf, name, data); err != nil {
		s.Log.Error("render", "template", name, "err", err)
		http.Error(w, "internal error", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	buf.WriteTo(w)
}
