package board

import (
	"cmp"
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"pdboard/internal/pagerduty"
	"pdboard/internal/redirector"
)

// The "Redirect alerts" card above On call now: a form that sends a
// project's alerts to another person for a while (pd-redirector), the
// active redirects under it, and a modal to change or end one.

// RedirectAPI is pd-redirector (see package redirector).
type RedirectAPI interface {
	Projects(ctx context.Context) ([]redirector.Project, error)
	Get(ctx context.Context, id string) (redirector.Redirect, error)
	Create(ctx context.Context, project string, ch redirector.Change, by string) (redirector.Redirect, error)
	Update(ctx context.Context, id string, ch redirector.Change, by string) (redirector.Redirect, error)
	End(ctx context.Context, id string) error
}

// pd-redirector records who creates and changes a redirect: the PagerDuty
// user the board acts as. An account-level API key has none, so with one
// redirects are view-only: no creating, changing or ending.
var errNoPDUser = errors.New("the board's PagerDuty key has no user")

const noPDUserText = "the board is signed in with an account-level API key, which has no PagerDuty user."

const (
	redirectsTTL     = 10 * time.Second
	redirectsTimeout = 5 * time.Second
	redirectPanel    = "redirects" // its name in sideCookie
	// redirectTimeFormat is how the modal shows times.
	redirectTimeFormat = "Mon 2 Jan 15:04"
)

// Redirects feeds the card. One is shared by every board: pd-redirector has
// one token for the whole board, not one per PagerDuty credential.
type Redirects struct {
	api      RedirectAPI
	projects *swr[[]redirector.Project]
}

func NewRedirects(api RedirectAPI) *Redirects {
	return &Redirects{api: api, projects: newSWR[[]redirector.Project](redirectsTTL, cacheErrorTTL)}
}

// list returns the projects with their redirects, cached (see swr).
func (c *Redirects) list(ctx context.Context) ([]redirector.Project, error) {
	return c.projects.get(ctx, "", false, c.api.Projects)
}

// reload fetches the projects now, so a change made here shows at once.
func (c *Redirects) reload(ctx context.Context) {
	v, err := c.api.Projects(ctx)
	c.projects.store("", v, err)
}

type redirectsView struct {
	Closed   bool   // folded by the user (sideCookie)
	Error    string // shown instead of the form and the list
	ViewOnly bool   // no PagerDuty user (errNoPDUser): a warning instead of the form
	Pick     bool   // To is a picker of PagerDuty users (see handleRedirectPeople)
	Projects []string
	Active   []redirectRow
}

type redirectRow struct {
	ID, Project, Email string
	Until, In          string
}

// buildRedirects is the card; nil without pd-redirector.
func (s *Server) buildRedirects(r *http.Request, loc *time.Location) *redirectsView {
	if s.Redirects == nil {
		return nil
	}
	ctx, cancel := detached(r.Context(), redirectsTimeout)
	defer cancel()
	v := &redirectsView{Closed: foldedPanels(r)[redirectPanel], Pick: s.People != nil, ViewOnly: s.redirectsViewOnly(ctx)}
	ps, err := s.Redirects.list(ctx)
	if err != nil {
		s.Log.Warn("load redirects", "err", err)
		v.Error = "Couldn't load redirects: " + redirectErrText(err)
		return v
	}
	now := s.now()
	for _, p := range ps {
		v.Projects = append(v.Projects, p.Name)
		// The list may be a few seconds old: one that has run out is gone.
		if rd := p.Redirect; rd != nil && rd.Until.After(now) {
			v.Active = append(v.Active, redirectRow{
				ID: rd.ID, Project: cmp.Or(rd.Project, p.Name), Email: rd.Email,
				Until: shortTime(rd.Until, now, loc), In: humanIn(rd.Until.Sub(now)),
			})
		}
	}
	return v
}

// GET /redirects: the card, for the page to swap in its list after a change.
func (s *Server) handleRedirects(w http.ResponseWriter, r *http.Request) {
	loc, _ := s.location(r, s.Settings(r))
	s.render(w, http.StatusOK, "redirects", s.buildRedirects(r, loc))
}

type redirectView struct {
	ErrorTitle, Error  string
	ID, Project, Email string
	Until, In          string
	Created, CreatedBy string
	Updated, UpdatedBy string // only once it was changed
	ViewOnly, Pick     bool   // as in redirectsView
}

// GET /redirects/{id}: the modal.
func (s *Server) handleRedirect(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), redirectsTimeout)
	defer cancel()
	rd, err := s.Redirects.api.Get(ctx, r.PathValue("id"))
	if err != nil {
		s.Log.Warn("load redirect", "id", r.PathValue("id"), "err", err)
		s.render(w, redirectStatus(err), "redirect.html", redirectView{ErrorTitle: "Couldn't load the redirect", Error: redirectErrText(err)})
		return
	}
	loc, _ := s.location(r, s.Settings(r))
	now := s.now()
	v := redirectView{
		ID: rd.ID, Project: rd.Project, Email: rd.Email,
		Pick: s.People != nil, ViewOnly: s.redirectsViewOnly(ctx),
		Until:     rd.Until.In(loc).Format(redirectTimeFormat),
		Created:   rd.CreatedAt.In(loc).Format(redirectTimeFormat),
		CreatedBy: rd.CreatedBy,
	}
	if rd.Changed() {
		v.Updated, v.UpdatedBy = rd.UpdatedAt.In(loc).Format(redirectTimeFormat), rd.UpdatedBy
	}
	if rd.Until.After(now) {
		v.In = humanIn(rd.Until.Sub(now))
	}
	s.render(w, http.StatusOK, "redirect.html", v)
}

type personOption struct {
	Name  string `json:"name"`
	Email string `json:"email"`
}

// GET /redirects/people: who the To picker offers, the people of the
// selected teams; ?query= searches every PagerDuty user by name or email.
// People without an email can't be redirected to and aren't offered.
func (s *Server) handleRedirectPeople(w http.ResponseWriter, r *http.Request) {
	if s.People == nil {
		writeError(w, http.StatusNotImplemented, "The people list is not available")
		return
	}
	ctx, cancel := detached(r.Context(), detailsTimeout)
	defer cancel()
	var users []pagerduty.User
	var err error
	label := ""
	if r.URL.Query().Has("query") {
		q, ok := searchQuery(w, r)
		if !ok {
			return
		}
		users, err = s.People.f.SearchUsers(ctx, q)
	} else {
		sel, _ := s.teamSelection(ctx, s.Settings(r))
		label = peopleLabel(sel.Mode)
		users, err = s.People.Users(ctx, sel.IDs)
	}
	if err != nil {
		s.Log.Warn("redirect: list users", "err", err)
		writeError(w, http.StatusBadGateway, listError(err, "people", "users.read"))
		return
	}
	out := []personOption{}
	for _, u := range users {
		if u.Email != "" {
			out = append(out, personOption{Name: cmp.Or(u.Name, u.Email), Email: u.Email})
		}
	}
	slices.SortFunc(out, func(a, b personOption) int { return cmpFold(a.Name, b.Name) })
	writeJSON(w, http.StatusOK, map[string]any{"label": label, "people": out})
}

// POST /redirects: project, email and duration or until.
func (s *Server) handleRedirectCreate(w http.ResponseWriter, r *http.Request) {
	by, ok := s.redirectBy(w, r, "Creating")
	if !ok {
		return
	}
	loc, _ := s.location(r, s.Settings(r))
	ch, bad := redirectChange(r, loc)
	if bad != "" {
		writeError(w, http.StatusBadRequest, bad)
		return
	}
	project := strings.TrimSpace(r.FormValue("project"))
	switch {
	case project == "":
		writeError(w, http.StatusBadRequest, "Choose a project.")
		return
	case ch.Email == "":
		writeError(w, http.StatusBadRequest, "Choose who gets the alerts.")
		return
	case ch.Duration == "" && ch.Until.IsZero():
		writeError(w, http.StatusBadRequest, "Enter how long: 2h, 90m, 1h30m, or a date and time.")
		return
	}
	ctx, cancel := detached(r.Context(), redirectsTimeout) // done even if the user leaves
	defer cancel()
	rd, err := s.Redirects.api.Create(ctx, project, ch, by)
	if err != nil {
		s.redirectFailed(w, r, "create redirect", err)
		return
	}
	s.Log.InfoContext(ctx, "redirect created", "id", rd.ID, "project", rd.Project, "to", rd.Email, "until", rd.Until, "by", by)
	s.Redirects.reload(ctx)
	writeJSON(w, http.StatusOK, map[string]string{"id": rd.ID})
}

// POST /redirects/{id}: a new email and/or end; empty fields stay as they are.
func (s *Server) handleRedirectUpdate(w http.ResponseWriter, r *http.Request) {
	by, ok := s.redirectBy(w, r, "Changing")
	if !ok {
		return
	}
	loc, _ := s.location(r, s.Settings(r))
	ch, bad := redirectChange(r, loc)
	if bad != "" {
		writeError(w, http.StatusBadRequest, bad)
		return
	}
	if ch == (redirector.Change{}) {
		writeError(w, http.StatusBadRequest, "Nothing to change.")
		return
	}
	ctx, cancel := detached(r.Context(), redirectsTimeout)
	defer cancel()
	rd, err := s.Redirects.api.Update(ctx, r.PathValue("id"), ch, by)
	if err != nil {
		s.redirectFailed(w, r, "change redirect", err)
		return
	}
	s.Log.InfoContext(ctx, "redirect changed", "id", rd.ID, "project", rd.Project, "to", rd.Email, "until", rd.Until, "by", by)
	s.Redirects.reload(ctx)
	writeJSON(w, http.StatusOK, map[string]string{"id": rd.ID})
}

// POST /redirects/{id}/end: the project's alerts go to on-call again.
func (s *Server) handleRedirectEnd(w http.ResponseWriter, r *http.Request) {
	by, ok := s.redirectBy(w, r, "Ending")
	if !ok {
		return
	}
	id := r.PathValue("id")
	ctx, cancel := detached(r.Context(), redirectsTimeout)
	defer cancel()
	if err := s.Redirects.api.End(ctx, id); err != nil {
		s.redirectFailed(w, r, "end redirect", err)
		return
	}
	s.Log.InfoContext(ctx, "redirect ended", "id", id, "by", by)
	s.Redirects.reload(ctx)
	writeJSON(w, http.StatusOK, map[string]string{"id": id})
}

// redirectsOn wraps a redirect route: 404 without pd-redirector.
func (s *Server) redirectsOn(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.Redirects == nil {
			http.NotFound(w, r)
			return
		}
		h(w, r)
	}
}

// redirectChange reads email and the end (duration, or until as the page's
// date and time in the user's zone) from the form; empty ones stay empty.
// bad says what is wrong with the input.
func redirectChange(r *http.Request, loc *time.Location) (ch redirector.Change, bad string) {
	ch.Email = strings.TrimSpace(r.FormValue("email"))
	ch.Duration = strings.TrimSpace(r.FormValue("duration"))
	until := strings.TrimSpace(r.FormValue("until"))
	switch {
	case ch.Duration != "" && until != "":
		return ch, "Enter a duration or an end time, not both."
	case ch.Duration != "":
		if _, err := time.ParseDuration(ch.Duration); err != nil {
			return ch, "How long: use 2h, 90m or 1h30m."
		}
	case until != "":
		t, err := parseLocal(until, loc)
		if err != nil {
			return ch, "Until: pick a date and time."
		}
		ch.Until = t
	}
	return ch, ""
}

// parseLocal reads a datetime-local value ("2026-12-16T09:00", seconds
// optional) in loc.
func parseLocal(v string, loc *time.Location) (time.Time, error) {
	t, err := time.ParseInLocation("2006-01-02T15:04", v, loc)
	if err != nil {
		t, err = time.ParseInLocation("2006-01-02T15:04:05", v, loc)
	}
	return t, err
}

func (s *Server) redirectFailed(w http.ResponseWriter, r *http.Request, what string, err error) {
	s.Log.WarnContext(r.Context(), what, "err", err)
	writeError(w, redirectStatus(err), redirectErrText(err))
}

// redirectStatus passes pd-redirector's own 400, 404 and 409 on; anything
// else is its failure (502). Its 401 (a wrong token) must not reach the
// page, which takes 401 to mean the user's session ended.
func redirectStatus(err error) int {
	if e, ok := errors.AsType[*redirector.Error](err); ok {
		switch e.Status {
		case http.StatusBadRequest, http.StatusNotFound, http.StatusConflict:
			return e.Status
		}
	}
	return http.StatusBadGateway
}

// redirectErrText is what the page shows for a pd-redirector error.
func redirectErrText(err error) string {
	if e, ok := errors.AsType[*redirector.Error](err); ok {
		if e.Status == http.StatusUnauthorized {
			return "pd-redirector refused the board's token (REDIRECTOR_TOKEN)."
		}
		return cmp.Or(e.Message, "pd-redirector answered "+http.StatusText(e.Status)+".")
	}
	if interrupted(err) {
		return "pd-redirector didn't answer in time."
	}
	return "couldn't reach pd-redirector."
}

// redirectActor is the email of the PagerDuty user the board acts as, for
// pd-redirector's created_by and updated_by; errNoPDUser for an account-level
// key, PagerDuty's error when it couldn't be asked.
func (s *Server) redirectActor(ctx context.Context) (string, error) {
	if s.Teams == nil {
		return "", errNoPDUser
	}
	ctx, cancel := detached(ctx, onCallTimeout)
	defer cancel()
	me, err := s.Teams.User(ctx)
	switch pagerduty.StatusCode(err) {
	case 0:
		if err != nil {
			return "", err // no answer
		}
		if me.Email == "" {
			return "", errNoPDUser
		}
		return me.Email, nil
	case http.StatusBadRequest, http.StatusForbidden, http.StatusNotFound:
		return "", errNoPDUser
	default:
		return "", err
	}
}

// redirectsViewOnly: no PagerDuty user to act as. When PagerDuty couldn't be
// asked, the form stays and a change says what went wrong.
func (s *Server) redirectsViewOnly(ctx context.Context) bool {
	_, err := s.redirectActor(ctx)
	return errors.Is(err, errNoPDUser)
}

// redirectBy is who creates, changes or ends a redirect; without one it
// answers the request itself. what is "Creating", "Changing" or "Ending".
func (s *Server) redirectBy(w http.ResponseWriter, r *http.Request, what string) (string, bool) {
	by, err := s.redirectActor(r.Context())
	switch {
	case errors.Is(err, errNoPDUser):
		writeError(w, http.StatusForbidden, what+" redirects isn't available: "+noPDUserText)
		return "", false
	case err != nil:
		s.Log.WarnContext(r.Context(), "redirect: read the PagerDuty user", "err", err)
		writeError(w, http.StatusBadGateway, "Couldn't read your PagerDuty user. Try again.")
		return "", false
	}
	return by, true
}
