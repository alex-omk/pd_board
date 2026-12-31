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

// Every incident is either in one user-defined group (the first one, in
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
}

func anyIncident(pagerduty.Incident) bool { return true }

func acked(i pagerduty.Incident) bool { return i.Status == pagerduty.StatusAcknowledged }

// openHigh: high urgency and nobody has acknowledged it yet.
func openHigh(i pagerduty.Incident) bool { return i.Urgency == pagerduty.UrgencyHigh && !acked(i) }

// openLow: low urgency and nobody has acknowledged it yet.
func openLow(i pagerduty.Incident) bool { return i.Urgency == pagerduty.UrgencyLow && !acked(i) }

// regularTabs come first; the first one is the default tab. It lists only
// incidents that are in no group; the others list grouped ones too. High and
// Low hold what nobody has acknowledged yet, Acknowledged the rest.
var regularTabs = []tabDef{
	{key: "all", label: "All", pred: anyIncident},
	{key: "acknowledged", label: "Acknowledged", pred: acked, grouped: true},
	{key: "high", label: "High", pred: openHigh, grouped: true},
	{key: "low", label: "Low", pred: openLow, grouped: true},
}

// ungroupedLabel is the first tab's name while groups have tabs of their own:
// it doesn't list their incidents then, so "All" would be wrong.
const ungroupedLabel = "Ungrouped"

// resolvedTabs are the regular tabs while the board shows resolved incidents:
// nobody has to acknowledge those any more, so High and Low hold them all.
var resolvedTabs = []tabDef{
	{key: "all", label: "All", pred: anyIncident},
	{key: "high", label: "High", grouped: true,
		pred: func(i pagerduty.Incident) bool { return i.Urgency == pagerduty.UrgencyHigh }},
	{key: "low", label: "Low", grouped: true,
		pred: func(i pagerduty.Incident) bool { return i.Urgency == pagerduty.UrgencyLow }},
}

func (v viewSel) regularTabs() []tabDef {
	if v.resolved() {
		return resolvedTabs
	}
	return regularTabs
}

func groupTabKey(id string) string { return "g-" + id }

// boardTabs returns the regular tabs followed by one tab per group.
func boardTabs(regular []tabDef, gl []groups.Group) []tabDef {
	out := slices.Clone(regular)
	if len(gl) > 0 {
		out[0].label = ungroupedLabel
	}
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
	for _, t := range boardTabs(regularTabs, gl) {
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
	sortResolved = "resolved"
	sortResolver = "resolver"
)

// defaultDir is the direction used when a column is first clicked:
// high urgency first, newest first, people A→Z.
var defaultDir = map[string]string{sortUrgency: "desc", sortCreated: "desc", sortAssignee: "asc", sortResolved: "desc", sortResolver: "asc"}

// sorts are the columns the view's table can be sorted by, the default first.
func (v viewSel) sorts() []string {
	if v.resolved() {
		return []string{sortResolved, sortUrgency, sortCreated, sortResolver}
	}
	return []string{sortCreated, sortUrgency, sortAssignee}
}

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
	// Resolved incidents only: when, how long after they were created, and by
	// whom ("" if PagerDuty doesn't say).
	Resolved, ResolvedISO, ResolvedAfter, ResolvedBy string
	// Group is the group tab the incident belongs to, "" for the regular
	// tabs. The page's JS uses it to adjust tab counters.
	Group string
	// Parent is the group row the incident is shown under (Rows mode).
	Parent string
	// Suggested pattern and name for the Group button; empty = no button.
	GroupPattern, GroupName string
	// The group the incident is in, shown in place of the Group button on the
	// regular tabs, and its tab's URL; empty = not shown.
	InGroup, InGroupURL string
}

// groupRowView is a collapsible row standing for a group's incidents in
// Rows mode; Members are rendered under it.
type groupRowView struct {
	ID, Name, Pattern string
	Urgency           string // highest urgency among the members
	Latest            string // age of the newest member
	LatestResolved    string // how long ago the last one was resolved
	Assigned          string // the single assignee, "N people" or ""
	ResolvedBy        string // "alice", "alice +2" (not "people": monitoring resolves too) or ""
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
	ViewSwitch      bool   // Open | Resolved
	Resolved        bool   // the board shows resolved incidents
	Period          string // "24 hours": how far back it goes
	OpenURL         string
	ResolvedURL     string
	Periods         []periodView
	More            bool   // PagerDuty has more of them than it returns
	LoadNote        string // what the list still lacks
	ReadyURL        string // the page asks here when to load again; "" = the list is complete
	Tabs            []tabView
	ActiveTab       string
	ActiveLabel     string
	ShowInAll       bool   // "N open" or "N resolved" in the header: no tab lists every incident
	InAll           int    // incidents in all tabs together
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
	Version         string // pd_board's version at the bottom of the page
	Year            int    // the copyright year next to it
	Theme           string // "light" or "dark" from the theme switch, "" = Auto

	// Pagination of Items.
	Page, Pages, PageSize int
	Total, From, To       int // items in the tab; shown range (1-based)
	PrevURL, NextURL      string
	PageLinks             []pageLink
	SizeOptions           []sizeOption

	OnCall     *onCallView     // sidebar, inline when its data is cached
	OnCallURL  string          // else: GET /oncall loads it after the page
	Redirects  *redirectsView  // "Redirect alerts" card above On call now; nil = none
	TeamPicker *teamPickerView // header team list; nil = no picker

	Assignee *assigneeFilterView // the "Assigned to" filter
}

// periodView is one choice of "Resolved in".
type periodView struct {
	Label, URL string
	On         bool
}

func pageURL(v viewSel, tab, sort, dir, mode string) string {
	q := url.Values{}
	v.addTo(q)
	if tab != regularTabs[0].key {
		q.Set("tab", tab)
	}
	if def := v.sorts()[0]; sort != def || dir != defaultDir[def] {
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
	sorts, key := parseView(q).sorts(), q.Get("sort")
	if !slices.Contains(sorts, key) {
		key = sorts[0]
	}
	dir := q.Get("dir")
	if dir != "asc" && dir != "desc" {
		dir = defaultDir[key]
	}
	return key, dir
}

// buildPage makes the page q asks for from the incidents of its view: the
// open ones, or the resolved ones.
func buildPage(snap Snapshot, gl []groups.Group, q url.Values, af assigneeFilter, interval time.Duration, loc *time.Location, now time.Time) pageData {
	view, mode := parseView(q), parseMode(q)
	tabGroups := gl // groups that get their own tab
	if mode == modeRows {
		tabGroups = nil
	}
	all := boardTabs(view.regularTabs(), tabGroups)
	active := all[0]
	for _, t := range all {
		if t.key == q.Get("tab") {
			active = t
		}
	}
	sortKey, dir := parseSort(q)
	p := pageScope{view: view, mode: mode, active: active, sortKey: sortKey, dir: dir, group: make(map[string]string, len(snap.Incidents))}
	for _, inc := range snap.Incidents {
		p.group[inc.ID] = groupOf(inc, gl)
	}

	d := pageData{
		Resolved:       view.resolved(),
		More:           snap.More,
		LoadNote:       snap.loadNote(),
		ReadyURL:       view.readyURL(snap),
		ActiveTab:      active.key,
		ActiveLabel:    active.label,
		Self:           p.url(active.key, sortKey, dir),
		Loading:        snap.UpdatedAt.IsZero(),
		RefreshSeconds: max(int(interval.Seconds()), 10),
		TimeZone:       loc.String(),
		ShowGroup:      active.group == groupRegular,
		GroupMode:      mode,
		// Explicit groups=tabs: a bare URL would fall back to the cookie.
		ModeTabsURL: withGroupsTabs(pageURL(view, active.key, sortKey, dir, modeTabs)),
		ModeRowsURL: pageURL(view, active.key, sortKey, dir, modeRows),
	}
	if active.group != groupRegular { // a group tab doesn't exist in Rows mode
		d.ModeRowsURL = pageURL(view, regularTabs[0].key, sortKey, dir, modeRows)
	}
	// Both sides open on the same tab in their own default order.
	inView := func(v viewSel, sort, dir string) string { return pageURL(v, active.key, sort, dir, mode) }
	d.OpenURL = inView(viewSel{}, sortCreated, defaultDir[sortCreated])
	d.ResolvedURL = inView(viewSel{days: resolvedPeriods[0]}, sortResolved, defaultDir[sortResolved])
	if view.resolved() {
		d.Period = periodLabel(view.days)
		for _, n := range resolvedPeriods {
			d.Periods = append(d.Periods, periodView{Label: periodLabel(n), URL: inView(viewSel{days: n}, sortKey, dir), On: n == view.days})
		}
	}
	if !snap.UpdatedAt.IsZero() {
		d.UpdatedAt = snap.UpdatedAt.In(loc).Format("15:04:05")
	}
	if snap.Err != nil {
		d.Err = snap.Err.Error()
		d.ErrAt = snap.ErrAt.In(loc).Format("15:04:05")
	}

	// The "Assigned to" filter: its list counts the open tab without it;
	// tabs, rows and pages show only what it leaves. Resolved incidents are
	// assigned to nobody any more, so there is nothing to filter.
	incidents := snap.Incidents
	if !view.resolved() {
		d.Assignee = af.view(incidents, func(inc pagerduty.Incident) bool { return p.in(active, inc) })
		incidents = af.apply(incidents)
	}
	// While the first tab is All, its counter is this number already.
	d.ShowInAll = len(tabGroups) > 0 && !d.Loading
	d.InAll = len(incidents)

	d.Tabs = p.tabs(all, incidents)
	d.Headers = p.headers()
	var rows []pagerduty.Incident
	for _, inc := range incidents {
		if p.in(active, inc) {
			rows = append(rows, inc)
		}
	}
	sortIncidents(rows, sortKey, dir)
	d.Items = p.items(rows, gl, d.ShowGroup, loc, now)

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

// pageScope is what the parts of a page have in common: open or resolved, the
// group mode, the open tab, the sort, and the group tab each incident belongs to.
type pageScope struct {
	view               viewSel
	mode, sortKey, dir string
	active             tabDef
	group              map[string]string // incident ID → groupOf
}

func (p pageScope) url(tab, sort, dir string) string {
	return pageURL(p.view, tab, sort, dir, p.mode)
}

// tabOf is the group tab an incident lives in, groupRegular if none. In Rows
// mode groups have no tabs, so every incident is on the regular ones.
func (p pageScope) tabOf(inc pagerduty.Incident) string {
	if p.mode == modeRows {
		return groupRegular
	}
	return p.group[inc.ID]
}

// in tells whether tab t lists, and counts, the incident.
func (p pageScope) in(t tabDef, inc pagerduty.Incident) bool {
	return (t.grouped || p.tabOf(inc) == t.group) && t.pred(inc)
}

// tabs is the tab bar with each tab's counters.
func (p pageScope) tabs(all []tabDef, incidents []pagerduty.Incident) []tabView {
	var out []tabView
	for _, t := range all {
		tv := tabView{Key: t.key, Label: t.label, URL: p.url(t.key, p.sortKey, p.dir), Active: t.key == p.active.key}
		if t.def != nil {
			tv.GroupID, tv.Pattern = t.def.ID, t.def.Pattern
		}
		for _, inc := range incidents {
			if p.in(t, inc) {
				tv.Count++
				// Red says something high is still open.
				if t.def != nil && inc.Urgency == pagerduty.UrgencyHigh && !p.view.resolved() {
					tv.HighN++
				}
			}
		}
		// An empty group tab leaves the bar until an incident lands in it
		// again; the open one stays, with its ✎ and ×.
		if t.def != nil && tv.Count == 0 && !tv.Active {
			continue
		}
		out = append(out, tv)
	}
	return out
}

// headers are the table's column headers; a sortable one links to its sort
// (the other direction when it is the current sort).
func (p pageScope) headers() []headerView {
	header := func(label, class, key string) headerView {
		h := headerView{Label: label, Class: class}
		if key == "" {
			return h
		}
		h.AriaSort = "none"
		nextDir := defaultDir[key]
		if key == p.sortKey {
			h.Indicator, h.AriaSort, nextDir = "▲", "ascending", "desc"
			if p.dir == "desc" {
				h.Indicator, h.AriaSort, nextDir = "▼", "descending", "asc"
			}
		}
		h.URL = p.url(p.active.key, key, nextDir)
		return h
	}
	hs := []headerView{
		header("Urgency", "col-urgency", sortUrgency),
		header("Title", "", ""),
		header("Created", "col-created", sortCreated),
	}
	if p.view.resolved() {
		return append(hs, header("Resolved", "col-created", sortResolved), header("Resolved by", "col-resolver", sortResolver))
	}
	assigned := header("Assigned to", "col-assignee", sortAssignee)
	assigned.Filter = true
	return append(hs, assigned)
}

// items are the open tab's rows in order; in Rows mode a group's incidents
// fold into one group row, which takes the place of its first member.
func (p pageScope) items(rows []pagerduty.Incident, gl []groups.Group, showGroup bool, loc *time.Location, now time.Time) []itemView {
	byID := make(map[string]*groups.Group, len(gl))
	for i := range gl {
		byID[groupTabKey(gl[i].ID)] = &gl[i]
	}
	var out []itemView
	groupItems := map[string]*groupRowView{}
	for _, inc := range rows {
		r := newRow(inc, loc, now)
		r.Group = p.tabOf(inc)
		g := byID[p.group[inc.ID]]
		if p.mode == modeRows && g != nil {
			gv := groupItems[g.ID]
			if gv == nil {
				gv = &groupRowView{ID: g.ID, Name: g.Name, Pattern: g.Pattern}
				groupItems[g.ID] = gv
				out = append(out, itemView{Group: gv})
			}
			r.Parent = g.ID
			gv.Members = append(gv.Members, r)
			continue
		}
		switch {
		case !showGroup: // the open tab is the group's own
		case r.Group == groupRegular:
			if !p.view.resolved() { // resolved incidents are only looked at
				r.GroupPattern, r.GroupName = groups.Suggest(r.Title)
			}
		case g != nil:
			r.InGroup, r.InGroupURL = g.Name, p.url(r.Group, p.sortKey, p.dir)
		}
		out = append(out, itemView{Row: &r})
	}
	return out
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
	var resolvers []string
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
		if m.ResolvedBy != "" && !slices.Contains(resolvers, m.ResolvedBy) {
			resolvers = append(resolvers, m.ResolvedBy)
		}
	}
	if len(resolvers) > 0 {
		gv.ResolvedBy = resolvers[0]
		if n := len(resolvers) - 1; n > 0 {
			gv.ResolvedBy += " +" + strconv.Itoa(n)
		}
	}
	var newest, resolved time.Time
	for _, inc := range incidents {
		if !member[inc.ID] {
			continue
		}
		if urgencyRank(inc.Urgency) > urgencyRank(gv.Urgency) {
			gv.Urgency = inc.Urgency
		}
		if inc.Urgency == pagerduty.UrgencyHigh && inc.Status != pagerduty.StatusResolved {
			gv.HasHigh = true
		}
		if inc.CreatedAt.After(newest) {
			newest = inc.CreatedAt
		}
		if at := inc.ResolvedTime(); at.After(resolved) {
			resolved = at
		}
	}
	gv.Latest = "latest " + humanAge(now.Sub(newest))
	if !resolved.IsZero() {
		gv.LatestResolved = "latest " + humanAge(now.Sub(resolved))
	}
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

// resolver is who (or what) resolved a resolved incident, "" if unknown.
func resolver(inc pagerduty.Incident) string {
	if inc.Status != pagerduty.StatusResolved || inc.LastStatusChangeBy == nil {
		return ""
	}
	return inc.LastStatusChangeBy.Summary
}

// sortIncidents sorts in place. Ties are broken by newest first (resolved
// ones: resolved last); incidents without a name always go last when sorting
// by people.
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
		case sortAssignee, sortResolver:
			name := firstAssignee
			if key == sortResolver {
				name = func(i pagerduty.Incident) string { return strings.ToLower(resolver(i)) }
			}
			na, nb := name(a), name(b)
			switch {
			case na == "" && nb != "":
				return 1
			case na != "" && nb == "":
				return -1
			}
			c = sign * strings.Compare(na, nb)
		case sortCreated:
			c = sign * a.CreatedAt.Compare(b.CreatedAt)
		case sortResolved:
			c = sign * a.ResolvedTime().Compare(b.ResolvedTime())
		}
		return cmp.Or(c, b.ResolvedTime().Compare(a.ResolvedTime()), b.CreatedAt.Compare(a.CreatedAt))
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
	r.Until, r.UntilISO = untilOf(inc, loc, now)
	if at := inc.ResolvedTime(); !at.IsZero() {
		r.Resolved, r.ResolvedISO = at.In(loc).Format("2006-01-02 15:04"), at.Format(time.RFC3339)
		r.ResolvedAfter = "after " + cmp.Or(spanText(at.Sub(inc.CreatedAt)), "<1m")
		r.ResolvedBy = resolver(inc)
	}
	return r
}

// humanAge is how long ago: "just now", "45m ago", "3h 5m ago", "2d 4h ago".
func humanAge(d time.Duration) string {
	if s := spanText(d); s != "" {
		return s + " ago"
	}
	return "just now"
}

// spanText is a duration as "45m", "3h 5m" or "2d 4h"; "" under a minute.
func spanText(d time.Duration) string {
	switch {
	case d < time.Minute:
		return ""
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh %dm", int(d.Hours()), int(d.Minutes())%60)
	default:
		return fmt.Sprintf("%dd %dh", int(d.Hours())/24, int(d.Hours())%24)
	}
}

// sameDay tells whether a and b (in the same location) fall on one date.
func sameDay(a, b time.Time) bool {
	ay, am, ad := a.Date()
	by, bm, bd := b.Date()
	return ay == by && am == bm && ad == bd
}
