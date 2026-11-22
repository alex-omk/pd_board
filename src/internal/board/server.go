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
}

type DetailsSource interface {
	Get(ctx context.Context, id string) (Details, error)
}

// Actions changes incident status in PagerDuty; nil hides the Acknowledge
// and Resolve buttons.
type Actions interface {
	Acknowledge(ctx context.Context, id string) error
	Resolve(ctx context.Context, id string) error
}

type GroupStore interface {
	All() []groups.Group
	Add(name, pattern string) (groups.Group, error)
	Update(id, name, pattern string) (groups.Group, error)
	Remove(id string) error
}

type Deps struct {
	Snapshots SnapshotSource
	Details   DetailsSource
	Groups    GroupStore
	Actions   Actions
	Location  *time.Location
	Log       *slog.Logger
	// UserName returns the signed-in user's display name; nil = no sign-in.
	UserName func(*http.Request) string
}

type Server struct {
	Deps
	tmpl    *template.Template
	now     func() time.Time
	handler http.Handler
}

func NewServer(d Deps) (*Server, error) {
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
	tmpl, err := template.New("").Funcs(funcs).ParseFS(webFS, "web/templates/*.html")
	if err != nil {
		return nil, err
	}
	static, err := fs.Sub(webFS, "web/static")
	if err != nil {
		return nil, err
	}

	s := &Server{Deps: d, tmpl: tmpl, now: time.Now}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", s.handleIndex)
	mux.HandleFunc("GET /incidents/{id}", s.handleIncident)
	mux.HandleFunc("POST /refresh", s.handleRefresh)
	mux.HandleFunc("POST /incidents/bulk", s.handleBulk)
	mux.HandleFunc("POST /incidents/{id}/acknowledge", s.handleStatus("acknowledge"))
	mux.HandleFunc("POST /incidents/{id}/resolve", s.handleStatus("resolve"))
	mux.HandleFunc("GET /groups/preview", s.handleGroupPreview)
	mux.HandleFunc("POST /groups", s.handleGroupCreate)
	mux.HandleFunc("POST /groups/{id}", s.handleGroupUpdate)
	mux.HandleFunc("POST /groups/{id}/delete", s.handleGroupDelete)
	mux.Handle("GET /static/", http.StripPrefix("/static/", http.FileServerFS(static)))
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte("ok\n"))
	})
	// Rejects cross-site POSTs (CSRF) based on Sec-Fetch-Site / Origin.
	s.handler = http.NewCrossOriginProtection().Handler(mux)
	return s, nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) { s.handler.ServeHTTP(w, r) }

// StaticHandler serves the board's CSS/JS at /static/ without a board
// behind it (the login and API key pages need them before any board exists).
func StaticHandler() (http.Handler, error) {
	static, err := fs.Sub(webFS, "web/static")
	if err != nil {
		return nil, err
	}
	return http.StripPrefix("/static/", http.FileServerFS(static)), nil
}

// groupModeCookie remembers each browser's Groups: Tabs | Rows choice.
const groupModeCookie = "pdboard_groups"

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if m := q.Get("groups"); m == modeRows || m == modeTabs {
		http.SetCookie(w, &http.Cookie{Name: groupModeCookie, Value: m, Path: "/", MaxAge: 365 * 24 * 3600, SameSite: http.SameSiteLaxMode, HttpOnly: true})
	} else if c, err := r.Cookie(groupModeCookie); err == nil {
		q.Set("groups", c.Value)
	}
	data := buildPage(s.Snapshots.Snapshot(), s.Groups.All(), q, s.Snapshots.Interval(), s.Location, s.now())
	data.ActionsEnabled = s.Actions != nil
	if s.UserName != nil {
		data.User = s.UserName(r)
	}
	data.Theme = theme.FromRequest(r)
	s.render(w, http.StatusOK, "index.html", data)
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
	gl := s.Groups.All()
	if i := slices.IndexFunc(gl, func(g groups.Group) bool { return g.ID == id }); i >= 0 {
		gl[i] = draft
	} else {
		gl = append(gl, draft)
	}
	key, n := groupTabKey(draft.ID), 0
	for _, inc := range s.Snapshots.Snapshot().Incidents {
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
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid group ID"})
		return
	}
	g, err := s.Groups.Update(id, r.FormValue("name"), r.FormValue("pattern"))
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, groups.ErrNotFound) {
			status = http.StatusNotFound
		}
		s.Log.Warn("update group", "id", id, "err", err)
		writeJSON(w, status, map[string]string{"error": "Couldn't save the group: " + err.Error()})
		return
	}
	s.Log.Info("group updated", "id", g.ID, "name", g.Name, "pattern", g.Pattern)
	target := groupTarget(r.FormValue("back"), g.ID)
	if strings.Contains(r.Header.Get("Accept"), "application/json") {
		writeJSON(w, http.StatusOK, map[string]string{"url": target})
		return
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

// handleGroupCreate adds a group and sends the browser to its new tab,
// keeping the current sort.
func (s *Server) handleGroupCreate(w http.ResponseWriter, r *http.Request) {
	g, err := s.Groups.Add(r.FormValue("name"), r.FormValue("pattern"))
	if err != nil {
		s.Log.Warn("create group", "err", err)
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Couldn't create the group: " + err.Error()})
		return
	}
	s.Log.Info("group created", "id", g.ID, "name", g.Name, "pattern", g.Pattern)
	target := groupTarget(r.FormValue("back"), g.ID)
	if strings.Contains(r.Header.Get("Accept"), "application/json") {
		writeJSON(w, http.StatusOK, map[string]string{"url": target})
		return
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

// groupTarget is where the browser goes after a group was created or edited:
// its tab in Tabs mode, back to the same page in Rows mode.
func groupTarget(backURL, id string) string {
	back, _ := url.Parse(safeBack(backURL))
	q := back.Query()
	if parseMode(q) == modeRows {
		return back.String()
	}
	key, dir := parseSort(q)
	return pageURL(groupTabKey(id), key, dir, modeTabs)
}

// handleGroupDelete removes a group; its incidents return to the regular
// tabs. If the deleted group's tab was open, the browser goes to All.
func (s *Server) handleGroupDelete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !groups.ValidID(id) {
		http.Error(w, "invalid group ID", http.StatusBadRequest)
		return
	}
	if err := s.Groups.Remove(id); err != nil {
		s.Log.Error("delete group", "id", id, "err", err)
		http.Error(w, "could not save groups: "+err.Error(), http.StatusInternalServerError)
		return
	}
	s.Log.Info("group deleted", "id", id)
	back, _ := url.Parse(safeBack(r.FormValue("back")))
	q := back.Query()
	if q.Get("tab") == groupTabKey(id) {
		q.Del("tab")
	}
	key, dir := parseSort(q)
	http.Redirect(w, r, pageURL(cmp.Or(q.Get("tab"), regularTabs[0].key), key, dir, parseMode(q)), http.StatusSeeOther)
}

// handleRefresh fetches incidents from PagerDuty right now. JS callers get
// JSON and reload the page; a plain form post is redirected back.
func (s *Server) handleRefresh(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), refreshTimeout)
	defer cancel()
	s.Snapshots.RefreshNow(ctx, refreshMinAge)

	snap := s.Snapshots.Snapshot()
	if strings.Contains(r.Header.Get("Accept"), "application/json") {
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
		wantsJSON := strings.Contains(r.Header.Get("Accept"), "application/json")
		fail := func(status int, msg string) {
			if wantsJSON {
				writeJSON(w, status, map[string]string{"error": msg})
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
		do, newStatus := s.Actions.Acknowledge, pagerduty.StatusAcknowledged
		if action == "resolve" {
			do, newStatus = s.Actions.Resolve, pagerduty.StatusResolved
		}
		if err := do(ctx, id); err != nil {
			if errors.Is(err, ErrAlreadyResolved) {
				fail(http.StatusConflict, err.Error())
				return
			}
			s.Log.Error(action, "id", id, "err", err)
			status := http.StatusBadGateway
			var apiErr *pagerduty.APIError
			// 401 from PagerDuty means a bad API token, not an expired board
			// session: keep it 502 so the page doesn't send the user to /login.
			if errors.As(err, &apiErr) && apiErr.StatusCode < 500 && apiErr.StatusCode != http.StatusTooManyRequests &&
				apiErr.StatusCode != http.StatusUnauthorized {
				status = apiErr.StatusCode
			}
			fail(status, "Couldn't "+action+": "+err.Error())
			return
		}

		if wantsJSON {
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
	if err := r.ParseForm(); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Bad request"})
		return
	}
	action := r.PostForm.Get("action")
	ids := r.PostForm["id"]
	switch {
	case s.Actions == nil:
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "Changing incidents is not available"})
		return
	case action != "acknowledge" && action != "resolve":
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Unknown action"})
		return
	case len(ids) == 0:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "No incidents selected"})
		return
	case len(ids) > maxBulk:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": fmt.Sprintf("Select at most %d incidents at a time", maxBulk)})
		return
	}
	for _, id := range ids {
		if !incidentIDRe.MatchString(id) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Invalid incident ID"})
			return
		}
	}

	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()
	results := make([]bulkResult, len(ids))
	sem := make(chan struct{}, 4) // a few at a time keeps us far from the rate limit
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			res := bulkResult{ID: id}
			var err error
			if action == "resolve" {
				err, res.Status = s.Actions.Resolve(ctx, id), pagerduty.StatusResolved
			} else {
				err, res.Status = s.Actions.Acknowledge(ctx, id), pagerduty.StatusAcknowledged
			}
			switch {
			case errors.Is(err, ErrAlreadyResolved):
				res.Status, res.Note = pagerduty.StatusResolved, "already resolved"
			case err != nil:
				res.Status, res.Error = "", err.Error()
			}
			results[i] = res
		})
	}
	wg.Wait()

	failed := 0
	for _, res := range results {
		if res.Error != "" {
			failed++
		}
	}
	s.Log.Info("bulk "+action, "count", len(ids), "failed", failed)
	writeJSON(w, http.StatusOK, map[string]any{"results": results})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

// safeBack only allows redirects to the board itself.
func safeBack(v string) string {
	if v == "/" || strings.HasPrefix(v, "/?") {
		return v
	}
	return "/"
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
		var apiErr *pagerduty.APIError
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound {
			status, title = http.StatusNotFound, "Incident not found"
		}
		s.Log.Error("load incident", "id", id, "err", err)
		s.render(w, status, "incident.html", incidentView{ErrorTitle: title, Error: err.Error()})
		return
	}
	s.render(w, http.StatusOK, "incident.html", buildIncidentView(d, s.Location, s.now()))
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
