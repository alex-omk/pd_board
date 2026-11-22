package board

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"pdboard/internal/pagerduty"
)

// Each user picks the teams the board shows (saved in their profile): all
// teams the credential can see, their own teams in PagerDuty, or a list.
// The incident list is polled once per credential for every team and
// filtered per request by the incidents' teams.

const teamsTTL = 10 * time.Minute

// TeamFetcher lists teams (the PagerDuty client).
type TeamFetcher interface {
	ListTeams(ctx context.Context) ([]pagerduty.Team, error)
	MyTeams(ctx context.Context) ([]pagerduty.Team, error)
}

type cachedTeams struct {
	at  time.Time
	v   []pagerduty.Team
	err error
}

// TeamsCache caches the teams a credential sees and its user's own teams.
type TeamsCache struct {
	f   TeamFetcher
	now func() time.Time

	mu        sync.Mutex
	all, mine cachedTeams
}

func NewTeamsCache(f TeamFetcher) *TeamsCache { return &TeamsCache{f: f, now: time.Now} }

func (c *TeamsCache) load(ctx context.Context, slot *cachedTeams, fetch func(context.Context) ([]pagerduty.Team, error)) ([]pagerduty.Team, error) {
	c.mu.Lock()
	s := *slot
	c.mu.Unlock()
	ttl := teamsTTL
	if s.err != nil {
		ttl = onCallErrorTTL
	}
	if !s.at.IsZero() && c.now().Sub(s.at) < ttl {
		return s.v, s.err
	}
	v, err := fetch(ctx)
	if !interrupted(err) {
		c.mu.Lock()
		*slot = cachedTeams{at: c.now(), v: v, err: err}
		c.mu.Unlock()
	}
	return v, err
}

// All is every team the credential can see.
func (c *TeamsCache) All(ctx context.Context) ([]pagerduty.Team, error) {
	return c.load(ctx, &c.all, c.f.ListTeams)
}

// Mine is the user's own teams; none for account-level API keys.
func (c *TeamsCache) Mine(ctx context.Context) []pagerduty.Team {
	v, _ := c.load(ctx, &c.mine, c.f.MyTeams)
	return v
}

// teamSelection is what a request shows: IDs nil = every team.
type teamSelection struct {
	IDs   []string
	Mode  string // "all", "mine" or "custom"
	Label string
}

type teamPickerView struct {
	Label     string
	Mode      string
	HasMine   bool
	MineCount int
	AllCount  int
	Teams     []teamOption
	Error     string
}

type teamOption struct {
	ID, Name string
	Mine     bool
	Selected bool
}

// teams resolves the user's choice ("" = their own teams, else all).
func (s *Server) teams(ctx context.Context, st Settings) (teamSelection, *teamPickerView) {
	if s.Teams == nil {
		return teamSelection{Mode: "all"}, nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), onCallTimeout)
	defer cancel()
	choice, err := st.Teams()
	if err != nil {
		s.Log.Error("load team choice", "err", err)
	}
	all, err := s.Teams.All(ctx)
	view := &teamPickerView{}
	if err != nil {
		s.Log.Warn("load teams", "err", err)
		view.Error = "Couldn't load teams from PagerDuty."
		if pdStatus(err) == http.StatusForbidden || pdStatus(err) == http.StatusUnauthorized {
			view.Error = "This sign-in can't list teams (a PagerDuty app needs the teams.read scope)."
		}
	}
	mine := s.Teams.Mine(ctx)
	mineIDs := make([]string, 0, len(mine))
	for _, t := range mine {
		mineIDs = append(mineIDs, t.ID)
	}
	// Teams the user belongs to but the list didn't return (no teams.read).
	names := map[string]string{}
	for _, t := range all {
		names[t.ID] = t.Name
	}
	for _, t := range mine {
		if _, ok := names[t.ID]; !ok {
			all = append(all, t)
			names[t.ID] = t.Name
		}
	}

	sel := teamSelection{Mode: "all", Label: "All teams"}
	switch {
	case choice == "mine" || (choice == "" && len(mineIDs) > 0):
		if len(mineIDs) > 0 {
			sel = teamSelection{IDs: mineIDs, Mode: "mine", Label: "My teams"}
		}
	case choice != "" && choice != "all":
		ids := strings.Split(choice, ",")
		var labels []string
		for _, id := range ids {
			labels = append(labels, cmpOr(names[id], id))
		}
		label := strings.Join(labels[:min(2, len(labels))], ", ")
		if len(labels) > 2 {
			label += " +" + itoa(len(labels)-2)
		}
		sel = teamSelection{IDs: ids, Mode: "custom", Label: label}
	}

	view.Label, view.Mode = sel.Label, sel.Mode
	view.HasMine, view.MineCount, view.AllCount = len(mineIDs) > 0, len(mineIDs), len(all)
	slices.SortFunc(all, func(a, b pagerduty.Team) int {
		am, bm := slices.Contains(mineIDs, a.ID), slices.Contains(mineIDs, b.ID)
		if am != bm { // own teams first
			if am {
				return -1
			}
			return 1
		}
		return strings.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name))
	})
	for _, t := range all {
		view.Teams = append(view.Teams, teamOption{ID: t.ID, Name: t.Name, Mine: slices.Contains(mineIDs, t.ID),
			Selected: sel.IDs != nil && slices.Contains(sel.IDs, t.ID)})
	}
	return sel, view
}

// forTeams keeps the incidents of the selected teams (all when ids is nil).
func forTeams(snap Snapshot, ids []string) Snapshot {
	if ids == nil {
		return snap
	}
	out := snap
	out.Incidents = nil
	for _, inc := range snap.Incidents {
		for _, t := range inc.Teams {
			if slices.Contains(ids, t.ID) {
				out.Incidents = append(out.Incidents, inc)
				break
			}
		}
	}
	return out
}

// handleTeams saves the team choice: teams=all|mine|T1,T2.
func (s *Server) handleTeams(w http.ResponseWriter, r *http.Request) {
	v := strings.TrimSpace(r.FormValue("teams"))
	if err := s.Settings(r).SetTeams(v); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Couldn't save teams: " + err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"teams": v})
}

func pdStatus(err error) int {
	var apiErr *pagerduty.APIError
	if errors.As(err, &apiErr) {
		return apiErr.StatusCode
	}
	return 0
}

func itoa(n int) string { return strconv.Itoa(n) }
