package board

import (
	"cmp"
	"context"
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
	Me(ctx context.Context) (pagerduty.Me, error)
}

// TeamsCache caches the teams a credential sees and the user it belongs to
// (with their own teams); cached answers are served at once and refreshed
// in the background.
type TeamsCache struct {
	f   TeamFetcher
	all *swr[[]pagerduty.Team]
	me  *swr[pagerduty.Me]
}

func NewTeamsCache(f TeamFetcher) *TeamsCache {
	return &TeamsCache{f: f, all: newSWR[[]pagerduty.Team](teamsTTL, cacheErrorTTL), me: newSWR[pagerduty.Me](teamsTTL, cacheErrorTTL)}
}

// All is every team the credential can see.
func (c *TeamsCache) All(ctx context.Context) ([]pagerduty.Team, error) {
	return c.all.get(ctx, "", false, c.f.ListTeams)
}

// Mine is the user's own teams; none for account-level API keys.
func (c *TeamsCache) Mine(ctx context.Context) []pagerduty.Team {
	return c.Me(ctx).Teams
}

// Me is the PagerDuty user of the credential; empty for account-level keys.
func (c *TeamsCache) Me(ctx context.Context) pagerduty.Me {
	v, _ := c.User(ctx)
	return v
}

// User is Me with PagerDuty's error: an account-level key has no user, and
// PagerDuty answers /users/me with a 4xx.
func (c *TeamsCache) User(ctx context.Context) (pagerduty.Me, error) {
	return c.me.get(ctx, "", false, c.f.Me)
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

// teamSelection resolves the user's choice ("" = their own teams, else
// all). It needs only the user's own teams (cached), not the full list, so
// the incident poll can start while the list for the picker loads.
func (s *Server) teamSelection(ctx context.Context, st Settings) (teamSelection, []pagerduty.Team) {
	if s.Teams == nil {
		return teamSelection{Mode: "all"}, nil
	}
	choice, err := st.Teams()
	if err != nil {
		s.Log.Error("load team choice", "err", err)
	}
	switch {
	case choice == "all":
		return teamSelection{Mode: "all", Label: "All teams"}, nil
	case choice != "" && choice != "mine":
		return teamSelection{IDs: strings.Split(choice, ","), Mode: "custom"}, nil
	}
	ctx, cancel := detached(ctx, onCallTimeout)
	defer cancel()
	mine := s.Teams.Mine(ctx)
	if len(mine) == 0 {
		return teamSelection{Mode: "all", Label: "All teams"}, nil
	}
	return teamSelection{IDs: idsOf(mine), Mode: "mine", Label: "My teams"}, mine
}

// teamPicker builds the header list for the selection: every team the
// credential sees, own teams first.
func (s *Server) teamPicker(ctx context.Context, sel teamSelection) *teamPickerView {
	if s.Teams == nil {
		return nil
	}
	ctx, cancel := detached(ctx, onCallTimeout)
	defer cancel()
	var all, mine []pagerduty.Team
	var allErr error
	var wg sync.WaitGroup
	wg.Go(func() { all, allErr = s.Teams.All(ctx) })
	wg.Go(func() { mine = s.Teams.Mine(ctx) })
	wg.Wait()

	view := &teamPickerView{}
	if allErr != nil {
		s.Log.Warn("load teams", "err", allErr)
		view.Error = listError(allErr, "teams", "teams.read")
	}
	mineIDs := idsOf(mine)
	names := map[string]string{}
	for _, t := range all {
		names[t.ID] = t.Name
	}
	for _, t := range mine { // own teams the list didn't return (no teams.read)
		if _, ok := names[t.ID]; !ok {
			all = append(all, t)
			names[t.ID] = t.Name
		}
	}
	label := sel.Label
	if sel.Mode == "custom" {
		var labels []string
		for _, id := range sel.IDs {
			labels = append(labels, cmp.Or(names[id], id))
		}
		label = strings.Join(labels[:min(2, len(labels))], ", ")
		if len(labels) > 2 {
			label += " +" + strconv.Itoa(len(labels)-2)
		}
	}
	view.Label, view.Mode = label, sel.Mode
	view.HasMine, view.MineCount, view.AllCount = len(mineIDs) > 0, len(mineIDs), len(all)
	slices.SortFunc(all, func(a, b pagerduty.Team) int {
		am, bm := slices.Contains(mineIDs, a.ID), slices.Contains(mineIDs, b.ID)
		if am != bm { // own teams first
			if am {
				return -1
			}
			return 1
		}
		return cmpFold(a.Name, b.Name)
	})
	for _, t := range all {
		view.Teams = append(view.Teams, teamOption{ID: t.ID, Name: t.Name, Mine: slices.Contains(mineIDs, t.ID),
			Selected: sel.IDs != nil && slices.Contains(sel.IDs, t.ID)})
	}
	return view
}

// idsOf is the IDs of teams, in their order.
func idsOf(teams []pagerduty.Team) []string {
	ids := make([]string, 0, len(teams))
	for _, t := range teams {
		ids = append(ids, t.ID)
	}
	return ids
}

// meID is the PagerDuty user ID of the credential, "" for account-level keys.
func (s *Server) meID(ctx context.Context) string {
	if s.Teams == nil {
		return ""
	}
	ctx, cancel := detached(ctx, onCallTimeout)
	defer cancel()
	return s.Teams.Me(ctx).ID
}

// forTeams keeps the incidents of the selected teams (all when ids is nil).
func forTeams(snap Snapshot, ids []string) Snapshot {
	if ids == nil {
		return snap
	}
	out := snap
	out.Incidents = nil
	for _, inc := range snap.Incidents {
		if inTeams(inc, ids) {
			out.Incidents = append(out.Incidents, inc)
		}
	}
	return out
}

// inTeams tells whether an incident is one of the teams' (any when ids is nil).
func inTeams(inc pagerduty.Incident, ids []string) bool {
	return ids == nil || slices.ContainsFunc(inc.Teams, func(t pagerduty.Reference) bool { return slices.Contains(ids, t.ID) })
}

// handleTeams saves the team choice: teams=all|mine|T1,T2.
func (s *Server) handleTeams(w http.ResponseWriter, r *http.Request) {
	v := strings.TrimSpace(r.FormValue("teams"))
	if err := s.Settings(r).SetTeams(v); err != nil {
		s.Log.WarnContext(r.Context(), "change teams", "err", err)
		writeError(w, http.StatusBadRequest, "Couldn't save teams: "+err.Error())
		return
	}
	s.Log.InfoContext(r.Context(), "teams changed", "teams", cmp.Or(v, "mine"))
	writeJSON(w, http.StatusOK, map[string]string{"teams": v})
}
