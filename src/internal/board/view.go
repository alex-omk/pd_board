package board

import (
	"cmp"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"pdboard/internal/groups"
	"pdboard/internal/pagerduty"
)

// Every open incident is either in one user-defined group (the first one, in
// creation order, whose pattern matches its title) or on the regular board.
// A tab lists the incidents of its group that match its pred.
const groupRegular = ""

type tabDef struct {
	key, label string
	group      string
	pred       func(pagerduty.Incident) bool
	def        *groups.Group
	// grouped: the tab also lists matching incidents of every group.
	grouped bool
	// countsGrouped: the counter also counts matching incidents of every
	// group, but the tab lists only ungrouped ones.
	countsGrouped bool
}

func anyIncident(pagerduty.Incident) bool { return true }

func acked(i pagerduty.Incident) bool { return i.Status == pagerduty.StatusAcknowledged }

// openHigh: high urgency and nobody has acknowledged it yet.
func openHigh(i pagerduty.Incident) bool { return i.Urgency == pagerduty.UrgencyHigh && !acked(i) }

// regularTabs come first; the first one is the default tab. High and Low list
// only incidents nobody has acknowledged yet; acknowledged ones are in
// Acknowledged (and All) only. High also lists grouped incidents, so none is
// missed behind a group tab; Low counts grouped ones but lists only the rest.
var regularTabs = []tabDef{
	{key: "all", label: "All", pred: anyIncident},
	{key: "acknowledged", label: "Acknowledged", pred: acked},
	{key: "high", label: "High", pred: openHigh, grouped: true},
	{key: "low", label: "Low", pred: func(i pagerduty.Incident) bool { return i.Urgency == pagerduty.UrgencyLow && !acked(i) }, countsGrouped: true},
}

func groupTabKey(id string) string { return "g-" + id }

// boardTabs returns the regular tabs followed by one tab per group.
func boardTabs(gl []groups.Group) []tabDef {
	out := slices.Clone(regularTabs)
	for i := range gl {
		g := &gl[i]
		out = append(out, tabDef{key: groupTabKey(g.ID), label: g.Name, group: groupTabKey(g.ID), pred: anyIncident, def: g})
	}
	return out
}

// inOrder puts items in the user's tab order (keys); items it doesn't name,
// such as a new group's tab, follow at the end in their default order.
func inOrder[T any](items []T, key func(T) string, order []string) []T {
	if len(order) == 0 {
		return items
	}
	pos := make(map[string]int, len(order))
	for i, k := range order {
		if _, ok := pos[k]; !ok {
			pos[k] = i
		}
	}
	rank := func(it T) int {
		if i, ok := pos[key(it)]; ok {
			return i
		}
		return len(order)
	}
	out := slices.Clone(items)
	slices.SortStableFunc(out, func(a, b T) int { return cmp.Compare(rank(a), rank(b)) })
	return out
}

// tabKeys returns the keys of every tab, group tabs included, in the user's order.
func tabKeys(gl []groups.Group, order []string) []string {
	var keys []string
	for _, t := range boardTabs(gl) {
		keys = append(keys, t.key)
	}
	return inOrder(keys, func(k string) string { return k }, order)
}

// newTabOrder is the tab order to save after a drag: all is every tab key in
// the current order, shown the tabs the page had, in their new order. Tabs
// the page didn't have (an empty group's, group tabs in Rows mode) keep
// their places; the shown ones fill the others. Unknown keys are dropped.
func newTabOrder(all, shown []string) []string {
	known := make(map[string]bool, len(all))
	for _, k := range all {
		known[k] = true
	}
	moved := make(map[string]bool, len(shown))
	var next []string
	for _, k := range shown {
		if known[k] && !moved[k] {
			moved[k] = true
			next = append(next, k)
		}
	}
	out := slices.Clone(all)
	for i, k := range out {
		if moved[k] {
			out[i], next = next[0], next[1:]
		}
	}
	return out
}

func incidentTitle(inc pagerduty.Incident) string {
	if inc.Title != "" {
		return inc.Title
	}
	return inc.Summary
}

// groupOf is the group tab an incident belongs to, groupRegular if none.
func groupOf(inc pagerduty.Incident, gl []groups.Group) string {
	title := incidentTitle(inc)
	for _, g := range gl {
		if g.Matches(title) {
			return groupTabKey(g.ID)
		}
	}
	return groupRegular
}

const (
	sortUrgency  = "urgency"
	sortCreated  = "created"
	sortAssignee = "assignee"

	defaultSort = sortCreated
)

// defaultDir is the direction used when a column is first clicked:
// high urgency first, newest first, assignee A→Z.
var defaultDir = map[string]string{sortUrgency: "desc", sortCreated: "desc", sortAssignee: "asc"}

type tabView struct {
	Key, Label, URL string
	Count           int
	Active          bool
	GroupID         string // set for group tabs (they get a delete ×)
	Pattern         string
	HighN           int // group tabs: high incidents, acknowledged or not (the counter turns red)
}

type headerView struct {
	Label, Class string
	URL          string // empty for non-sortable columns
	Indicator    string
	AriaSort     string
	Filter       bool // the "Assigned to" funnel
}

type assigneeView struct {
	ID, Name, URL string
}

type rowView struct {
	ID         string
	Status     string
	Number     int
	Title      string
	URL        string
	Urgency    string
	Created    string
	CreatedISO string
	Age        string
	Assignees  []assigneeView
	// Until is when PagerDuty triggers an acknowledged incident again (a
	// snooze or the acknowledgement timeout runs out); empty if never.
	Until, UntilISO string
	// Group is the group tab the incident belongs to, "" for the regular
	// tabs. The page's JS uses it to adjust tab counters.
	Group string
	// Parent is the group row the incident is shown under (Rows mode).
	Parent string
	// Suggested pattern and name for the Group button; empty = no button.
	GroupPattern, GroupName string
}

// groupRowView is a collapsible row standing for a group's incidents in
// Rows mode; Members are rendered under it.
type groupRowView struct {
	ID, Name, Pattern string
	Urgency           string // highest urgency among the members
	Latest            string // age of the newest member
	Assigned          string // the single assignee, "N people" or ""
	AckN              int    // members that can still be acknowledged
	SnoozeN           int    // acknowledged members (they can be snoozed)
	HasHigh           bool   // a high member, acknowledged or not: "N incidents" turns red
	Members           []rowView
}

type rowCtx struct {
	Row  *rowView
	Page pageData
}

// itemView is one entry of the table: an incident or a group row.
type itemView struct {
	Row   *rowView
	Group *groupRowView
}

const (
	modeTabs = "tabs"
	modeRows = "rows"
)

// parseMode returns how groups are shown: as their own tabs or as rows.
func parseMode(q url.Values) string {
	if q.Get("groups") == modeRows {
		return modeRows
	}
	return modeTabs
}

type pageData struct {
	Tabs            []tabView
	ActiveTab       string
	ActiveLabel     string
	Self            string // current page URL, used to come back after a form post
	Headers         []headerView
	ShowGroup       bool // Group button (regular tabs only)
	ActionsEnabled  bool // Acknowledge / Resolve buttons
	ReassignEnabled bool // Reassign buttons and their picker
	GroupMode       string
	ModeTabsURL     string
	ModeRowsURL     string
	Items           []itemView
	Rows            []rowView // every incident row in display order (incl. group members)
	Loading         bool
	UpdatedAt       string
	Err             string
	ErrAt           string
	RefreshSeconds  int
	TimeZone        string // zone the times are shown in
	TZAuto          bool   // the zone is the browser's (Auto), not one the user picked
	User            string // signed-in user's name; empty hides the header block
	Theme           string // "light" or "dark" from the theme switch, "" = Auto

	// Pagination of Items.
	Page, Pages, PageSize int
	Total, From, To       int // items in the tab; shown range (1-based)
	PrevURL, NextURL      string
	PageLinks             []pageLink
	SizeOptions           []sizeOption

	OnCall     *onCallView     // sidebar, inline when its data is cached
	OnCallURL  string          // else: GET /oncall loads it after the page
	TeamPicker *teamPickerView // header team list; nil = no picker

	Assignee *assigneeFilterView // the "Assigned to" filter
}

func pageURL(tab, sort, dir, mode string) string {
	q := url.Values{}
	if tab != regularTabs[0].key {
		q.Set("tab", tab)
	}
	if sort != defaultSort || dir != defaultDir[defaultSort] {
		q.Set("sort", sort)
		q.Set("dir", dir)
	}
	if mode == modeRows {
		q.Set("groups", modeRows)
	}
	if len(q) == 0 {
		return "/"
	}
	return "/?" + q.Encode()
}

func withGroupsTabs(u string) string {
	if u == "/" {
		return "/?groups=tabs"
	}
	return u + "&groups=tabs"
}

func parseSort(q url.Values) (string, string) {
	key := q.Get("sort")
	if _, ok := defaultDir[key]; !ok {
		key = defaultSort
	}
	dir := q.Get("dir")
	if dir != "asc" && dir != "desc" {
		dir = defaultDir[key]
	}
	return key, dir
}

func buildPage(snap Snapshot, gl []groups.Group, q url.Values, af assigneeFilter, interval time.Duration, loc *time.Location, now time.Time) pageData {
	mode := parseMode(q)
	tabGroups := gl // groups that get their own tab
	if mode == modeRows {
		tabGroups = nil
	}
	all := boardTabs(tabGroups)
	active := all[0]
	for _, t := range all {
		if t.key == q.Get("tab") {
			active = t
		}
	}
	sortKey, dir := parseSort(q)
	urlFor := func(tab, sort, dir string) string { return pageURL(tab, sort, dir, mode) }

	d := pageData{
		ActiveTab:      active.key,
		ActiveLabel:    active.label,
		Self:           urlFor(active.key, sortKey, dir),
		Loading:        snap.UpdatedAt.IsZero(),
		RefreshSeconds: max(int(interval.Seconds()), 10),
		TimeZone:       loc.String(),
		ShowGroup:      active.group == groupRegular,
		GroupMode:      mode,
		// Explicit groups=tabs: a bare URL would fall back to the cookie.
		ModeTabsURL: withGroupsTabs(pageURL(active.key, sortKey, dir, modeTabs)),
		ModeRowsURL: pageURL(active.key, sortKey, dir, modeRows),
	}
	if active.group != groupRegular { // a group tab doesn't exist in Rows mode
		d.ModeRowsURL = pageURL(regularTabs[0].key, sortKey, dir, modeRows)
	}
	if !snap.UpdatedAt.IsZero() {
		d.UpdatedAt = snap.UpdatedAt.In(loc).Format("15:04:05")
	}
	if snap.Err != nil {
		d.Err = snap.Err.Error()
		d.ErrAt = snap.ErrAt.In(loc).Format("15:04:05")
	}

	group := make(map[string]string, len(snap.Incidents))
	for _, inc := range snap.Incidents {
		group[inc.ID] = groupOf(inc, gl)
	}
	// In Tabs mode a group's incidents live in its tab (and open high ones in
	// High too); in Rows mode they stay in the regular tabs (and their counters).
	tabOf := func(inc pagerduty.Incident) string {
		if mode == modeRows {
			return groupRegular
		}
		return group[inc.ID]
	}
	in := func(t tabDef, inc pagerduty.Incident) bool {
		return (t.grouped || tabOf(inc) == t.group) && t.pred(inc)
	}
	counts := func(t tabDef, inc pagerduty.Incident) bool {
		return in(t, inc) || t.countsGrouped && t.pred(inc)
	}

	// The "Assigned to" filter: its list counts the open tab without it;
	// tabs, rows and pages show only what it leaves.
	d.Assignee = af.view(snap.Incidents, func(inc pagerduty.Incident) bool { return in(active, inc) })
	incidents := af.apply(snap.Incidents)

	for _, t := range all {
		tv := tabView{Key: t.key, Label: t.label, URL: urlFor(t.key, sortKey, dir), Active: t.key == active.key}
		if t.def != nil {
			tv.GroupID, tv.Pattern = t.def.ID, t.def.Pattern
		}
		for _, inc := range incidents {
			if counts(t, inc) {
				tv.Count++
				if t.def != nil && inc.Urgency == pagerduty.UrgencyHigh {
					tv.HighN++
				}
			}
		}
		// An empty group tab leaves the bar until an incident lands in it
		// again; the open one stays, with its ✎ and ×.
		if t.def != nil && tv.Count == 0 && !tv.Active {
			continue
		}
		d.Tabs = append(d.Tabs, tv)
	}

	header := func(label, class, key string) headerView {
		h := headerView{Label: label, Class: class}
		if key == "" {
			return h
		}
		h.AriaSort = "none"
		nextDir := defaultDir[key]
		if key == sortKey {
			h.Indicator, h.AriaSort = "▲", "ascending"
			if dir == "desc" {
				h.Indicator, h.AriaSort = "▼", "descending"
			}
			nextDir = map[string]string{"asc": "desc", "desc": "asc"}[dir]
		}
		h.URL = urlFor(active.key, key, nextDir)
		return h
	}
	d.Headers = []headerView{
		header("Urgency", "col-urgency", sortUrgency),
		header("Title", "", ""),
		header("Created", "col-created", sortCreated),
		header("Assigned to", "col-assignee", sortAssignee),
	}
	d.Headers[3].Filter = true

	var rows []pagerduty.Incident
	for _, inc := range incidents {
		if in(active, inc) {
			rows = append(rows, inc)
		}
	}
	sortIncidents(rows, sortKey, dir)

	byID := make(map[string]*groups.Group, len(gl))
	for i := range gl {
		byID[groupTabKey(gl[i].ID)] = &gl[i]
	}
	groupItems := map[string]*groupRowView{}
	for _, inc := range rows {
		r := newRow(inc, loc, now)
		r.Group = tabOf(inc)
		g := byID[group[inc.ID]]
		if mode == modeRows && g != nil {
			gv := groupItems[g.ID]
			if gv == nil {
				// The group row takes the place of its first member in the sort.
				gv = &groupRowView{ID: g.ID, Name: g.Name, Pattern: g.Pattern}
				groupItems[g.ID] = gv
				d.Items = append(d.Items, itemView{Group: gv})
			}
			r.Parent = g.ID
			gv.Members = append(gv.Members, r)
			continue
		}
		if d.ShowGroup && r.Group == groupRegular { // High also lists grouped ones
			r.GroupPattern, r.GroupName = groups.Suggest(r.Title)
		}
		d.Items = append(d.Items, itemView{Row: &r})
	}

	for i := range d.Items {
		if gv := d.Items[i].Group; gv != nil {
			summarizeGroup(gv, rows, now)
		}
	}
	paginate(&d, q)
	for i := range d.Items {
		if gv := d.Items[i].Group; gv != nil {
			d.Rows = append(d.Rows, gv.Members...)
		} else {
			d.Rows = append(d.Rows, *d.Items[i].Row)
		}
	}
	return d
}

// Rows per page: the allowed sizes and the default (same as package profiles).
var pageSizes = []int{10, 20, 50}

const defaultPageSize = 20

type pageLink struct {
	Label   string
	URL     string
	Current bool
	Gap     bool // "…" between page numbers
}

type sizeOption struct {
	N        int
	URL      string
	Selected bool
}

// parsePageSize reads ?size= (the handler fills it from the user's profile).
func parsePageSize(q url.Values) int {
	n, err := strconv.Atoi(q.Get("size"))
	if err != nil || !slices.Contains(pageSizes, n) {
		return defaultPageSize
	}
	return n
}

// withParam adds one query parameter to a board URL.
func withParam(u, key, value string) string {
	sep := "?"
	if strings.Contains(u, "?") {
		sep = "&"
	}
	return u + sep + key + "=" + url.QueryEscape(value)
}

// paginate cuts d.Items to the requested page. In Rows mode a group with its
// members counts as one item. Page links keep the tab, sort and mode.
func paginate(d *pageData, q url.Values) {
	size := parsePageSize(q)
	total := len(d.Items)
	pages := max(1, (total+size-1)/size)
	page, err := strconv.Atoi(q.Get("page"))
	if err != nil || page < 1 {
		page = 1
	}
	page = min(page, pages)
	from, to := (page-1)*size, min(page*size, total)
	d.Items = d.Items[from:to]

	base := d.Self // tab, sort and mode, no page
	at := func(p int) string {
		if p == 1 {
			return base
		}
		return withParam(base, "page", strconv.Itoa(p))
	}
	d.Page, d.Pages, d.PageSize, d.Total = page, pages, size, total
	if total > 0 {
		d.From, d.To = from+1, to
	}
	d.Self = at(page)
	if page > 1 {
		d.PrevURL = at(page - 1)
	}
	if page < pages {
		d.NextURL = at(page + 1)
	}
	// 1 … 4 5 6 … 12: first, last and two around the current page.
	last := 0
	for p := 1; p <= pages; p++ {
		if p != 1 && p != pages && (p < page-1 || p > page+1) {
			continue
		}
		if last != 0 && p > last+1 {
			d.PageLinks = append(d.PageLinks, pageLink{Label: "…", Gap: true})
		}
		d.PageLinks = append(d.PageLinks, pageLink{Label: strconv.Itoa(p), URL: at(p), Current: p == page})
		last = p
	}
	for _, n := range pageSizes {
		d.SizeOptions = append(d.SizeOptions, sizeOption{N: n, URL: withParam(base, "size", strconv.Itoa(n)), Selected: n == size})
	}
}

// summarizeGroup fills the group row's columns from its members.
func summarizeGroup(gv *groupRowView, incidents []pagerduty.Incident, now time.Time) {
	member := make(map[string]bool, len(gv.Members))
	people := map[string]bool{}
	var single string
	for _, m := range gv.Members {
		member[m.ID] = true
		if m.Status != pagerduty.StatusAcknowledged {
			gv.AckN++
		} else {
			gv.SnoozeN++
		}
		for _, a := range m.Assignees {
			if !people[a.Name] {
				people[a.Name] = true
				single = a.Name
			}
		}
	}
	var newest time.Time
	for _, inc := range incidents {
		if !member[inc.ID] {
			continue
		}
		if urgencyRank(inc.Urgency) > urgencyRank(gv.Urgency) {
			gv.Urgency = inc.Urgency
		}
		if inc.Urgency == pagerduty.UrgencyHigh {
			gv.HasHigh = true
		}
		if inc.CreatedAt.After(newest) {
			newest = inc.CreatedAt
		}
	}
	gv.Latest = "latest " + humanAge(now.Sub(newest))
	switch len(people) {
	case 0:
	case 1:
		gv.Assigned = single
	default:
		gv.Assigned = fmt.Sprintf("%d people", len(people))
	}
}

func urgencyRank(u string) int {
	switch u {
	case pagerduty.UrgencyHigh:
		return 2
	case pagerduty.UrgencyLow:
		return 1
	}
	return 0
}

func firstAssignee(inc pagerduty.Incident) string {
	if len(inc.Assignments) == 0 {
		return ""
	}
	return strings.ToLower(inc.Assignments[0].Assignee.Summary)
}

// sortIncidents sorts in place. Ties are broken by newest first; unassigned
// incidents always go last when sorting by assignee.
func sortIncidents(list []pagerduty.Incident, key, dir string) {
	sign := 1
	if dir == "desc" {
		sign = -1
	}
	slices.SortStableFunc(list, func(a, b pagerduty.Incident) int {
		var c int
		switch key {
		case sortUrgency:
			c = sign * cmp.Compare(urgencyRank(a.Urgency), urgencyRank(b.Urgency))
		case sortAssignee:
			na, nb := firstAssignee(a), firstAssignee(b)
			switch {
			case na == "" && nb != "":
				return 1
			case na != "" && nb == "":
				return -1
			}
			c = sign * strings.Compare(na, nb)
		case sortCreated:
			c = sign * a.CreatedAt.Compare(b.CreatedAt)
		}
		if c != 0 {
			return c
		}
		return b.CreatedAt.Compare(a.CreatedAt)
	})
}

func newRow(inc pagerduty.Incident, loc *time.Location, now time.Time) rowView {
	title := incidentTitle(inc)
	r := rowView{
		ID:         inc.ID,
		Status:     inc.Status,
		Number:     inc.IncidentNumber,
		Title:      title,
		URL:        inc.HTMLURL,
		Urgency:    inc.Urgency,
		Created:    inc.CreatedAt.In(loc).Format("2006-01-02 15:04"),
		CreatedISO: inc.CreatedAt.Format(time.RFC3339),
		Age:        humanAge(now.Sub(inc.CreatedAt)),
	}
	for _, a := range inc.Assignments {
		r.Assignees = append(r.Assignees, assigneeView{ID: a.Assignee.ID, Name: a.Assignee.Summary, URL: a.Assignee.HTMLURL})
	}
	if at := inc.TriggersAgainAt(); !at.IsZero() {
		r.Until, r.UntilISO = untilLabel(at, loc, now), at.Format(time.RFC3339)
	}
	return r
}

func humanAge(d time.Duration) string {
	switch {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh %dm ago", int(d.Hours()), int(d.Minutes())%60)
	default:
		return fmt.Sprintf("%dd %dh ago", int(d.Hours())/24, int(d.Hours())%24)
	}
}
