package board

import (
	"cmp"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"unicode/utf8"

	"pdboard/internal/pagerduty"
)

// Each user can narrow the table to incidents assigned to some people (the
// funnel in the "Assigned to" header), saved in their profile. Tab counters
// count what the filter leaves; the list next to each person counts their
// incidents in the open tab.

const (
	pickMe   = "me"   // the signed-in user's PagerDuty user
	pickNone = "none" // incidents assigned to nobody

	maxPicks    = 200
	maxPickName = 200
)

// assigneePick is one ticked entry. The name is kept so a ticked person who
// has no incidents at the moment still shows up (and can be unticked).
type assigneePick struct {
	ID   string `json:"id"`
	Name string `json:"name,omitempty"`
}

// assigneeFilter is the user's filter with "me" resolved.
type assigneeFilter struct {
	picks []assigneePick
	me    string // PagerDuty user ID of the credential, "" if it has none
}

func (f assigneeFilter) ticked(id string) bool {
	return slices.ContainsFunc(f.picks, func(p assigneePick) bool { return p.ID == id })
}

// users are the PagerDuty user IDs the filter keeps.
func (f assigneeFilter) users() map[string]bool {
	m := map[string]bool{}
	for _, p := range f.picks {
		switch p.ID {
		case pickNone:
		case pickMe:
			if f.me != "" {
				m[f.me] = true
			}
		default:
			m[p.ID] = true
		}
	}
	return m
}

// active is how many entries are ticked ("me" only counts when known).
func (f assigneeFilter) active() int {
	n := 0
	for _, p := range f.picks {
		if p.ID != pickMe || f.me != "" {
			n++
		}
	}
	return n
}

// matcher reports whether the filter leaves an incident on the board (every
// incident when nothing is ticked); the ticked people are worked out once.
func (f assigneeFilter) matcher() func(pagerduty.Incident) bool {
	if f.active() == 0 {
		return func(pagerduty.Incident) bool { return true }
	}
	users, none := f.users(), f.ticked(pickNone)
	return func(inc pagerduty.Incident) bool {
		if len(inc.Assignments) == 0 {
			return none
		}
		for _, a := range inc.Assignments {
			if users[a.Assignee.ID] {
				return true
			}
		}
		return false
	}
}

// apply keeps the incidents the filter allows (all when nothing is ticked).
func (f assigneeFilter) apply(list []pagerduty.Incident) []pagerduty.Incident {
	if f.active() == 0 {
		return list
	}
	keep := f.matcher()
	var out []pagerduty.Incident
	for _, inc := range list {
		if keep(inc) {
			out = append(out, inc)
		}
	}
	return out
}

type assigneeFilterView struct {
	Active int // ticked entries; 0 = everyone
	HasMe  bool
	Me     assigneeOption
	None   assigneeOption
	People []assigneeOption
}

type assigneeOption struct {
	ID, Name string
	Count    int // incidents in the open tab
	Selected bool
}

// view lists everyone assigned to the user's incidents (plus ticked people
// who have none now); counts are for the open tab without the filter.
func (f assigneeFilter) view(all []pagerduty.Incident, inTab func(pagerduty.Incident) bool) *assigneeFilterView {
	v := &assigneeFilterView{
		Active: f.active(),
		HasMe:  f.me != "",
		Me:     assigneeOption{ID: pickMe, Name: "Me", Selected: f.ticked(pickMe)},
		None:   assigneeOption{ID: pickNone, Name: "Unassigned", Selected: f.ticked(pickNone)},
	}
	people := map[string]*assigneeOption{}
	for _, inc := range all {
		tab := inTab(inc)
		if len(inc.Assignments) == 0 && tab {
			v.None.Count++
		}
		for _, a := range inc.Assignments {
			id := a.Assignee.ID
			if id == "" {
				continue
			}
			if id == f.me {
				if tab {
					v.Me.Count++
				}
				continue // "Me" stands for them
			}
			o := people[id]
			if o == nil {
				o = &assigneeOption{ID: id, Name: cmp.Or(a.Assignee.Summary, id), Selected: f.ticked(id)}
				people[id] = o
			}
			if tab {
				o.Count++
			}
		}
	}
	for _, p := range f.picks {
		if p.ID == pickMe || p.ID == pickNone || p.ID == f.me || people[p.ID] != nil {
			continue
		}
		people[p.ID] = &assigneeOption{ID: p.ID, Name: cmp.Or(p.Name, p.ID), Selected: true}
	}
	for _, o := range people {
		v.People = append(v.People, *o)
	}
	slices.SortFunc(v.People, func(a, b assigneeOption) int { return cmpFold(a.Name, b.Name) })
	return v
}

// loadAssigneeFilter reads the user's saved filter.
func (s *Server) loadAssigneeFilter(st Settings) assigneeFilter {
	raw, err := st.Assignees()
	if err != nil {
		s.Log.Error("load assignee filter", "err", err)
	}
	var f assigneeFilter
	if raw != "" {
		if err := json.Unmarshal([]byte(raw), &f.picks); err != nil {
			s.Log.Warn("bad saved assignee filter", "err", err)
			f.picks = nil
		}
	}
	return f
}

func validPickID(id string) bool {
	return id == pickMe || id == pickNone || incidentIDRe.MatchString(id)
}

// handleAssignees saves the "Assigned to" filter: repeated id (a PagerDuty
// user ID, "me" or "none") with a name for each; none = everyone.
func (s *Server) handleAssignees(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		writeError(w, http.StatusBadRequest, "Bad request")
		return
	}
	ids, names := r.PostForm["id"], r.PostForm["name"]
	if len(ids) > maxPicks {
		writeError(w, http.StatusBadRequest, "Too many people")
		return
	}
	var picks []assigneePick
	for i, id := range ids {
		if !validPickID(id) {
			writeError(w, http.StatusBadRequest, "Invalid user ID")
			return
		}
		if slices.ContainsFunc(picks, func(p assigneePick) bool { return p.ID == id }) {
			continue
		}
		var name string
		if i < len(names) && id != pickMe && id != pickNone {
			name = strings.TrimSpace(names[i])
			if !utf8.ValidString(name) || utf8.RuneCountInString(name) > maxPickName {
				name = ""
			}
		}
		picks = append(picks, assigneePick{ID: id, Name: name})
	}
	var v string
	if len(picks) > 0 {
		b, _ := json.Marshal(picks)
		v = string(b)
	}
	if err := s.Settings(r).SetAssignees(v); err != nil {
		s.Log.WarnContext(r.Context(), "change assignee filter", "err", err)
		writeError(w, http.StatusBadRequest, "Couldn't save the filter: "+err.Error())
		return
	}
	var who []string
	for _, p := range picks {
		who = append(who, cmp.Or(p.Name, p.ID))
	}
	s.Log.InfoContext(r.Context(), "assignee filter changed", "assignees", cmp.Or(strings.Join(who, ", "), "everyone"))
	writeJSON(w, http.StatusOK, map[string]int{"active": len(picks)})
}
