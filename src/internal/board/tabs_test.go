package board

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"
)

func TestTabOrderHelpers(t *testing.T) {
	id := func(k string) string { return k }
	// Saved order first; a key it doesn't name (a new group) goes last, a key
	// that no longer exists is ignored.
	keys := []string{"all", "acknowledged", "high", "low", "g-a", "g-b", "g-new"}
	got := inOrder(keys, id, []string{"g-b", "high", "gone", "all", "acknowledged", "low", "g-a"})
	if want := "g-b|high|all|acknowledged|low|g-a|g-new"; strings.Join(got, "|") != want {
		t.Errorf("inOrder = %v, want %s", got, want)
	}
	if got := inOrder(keys, id, nil); strings.Join(got, "|") != strings.Join(keys, "|") {
		t.Errorf("no saved order must keep the default: %v", got)
	}

	// The page had no tab for g-b (empty): it keeps its place, the shown tabs
	// fill the others. Unknown and repeated keys are dropped.
	all := []string{"all", "acknowledged", "high", "low", "g-a", "g-b", "g-c"}
	got = newTabOrder(all, []string{"g-c", "all", "acknowledged", "high", "low", "g-a", "bogus", "g-c"})
	if want := "g-c|all|acknowledged|high|low|g-b|g-a"; strings.Join(got, "|") != want {
		t.Errorf("newTabOrder = %v, want %s", got, want)
	}
	// Rows mode: only the regular tabs are on the page; groups stay put.
	got = newTabOrder(all, []string{"high", "all", "acknowledged", "low"})
	if want := "high|all|acknowledged|low|g-a|g-b|g-c"; strings.Join(got, "|") != want {
		t.Errorf("newTabOrder (rows) = %v, want %s", got, want)
	}
}

func TestTabOrderEndpoint(t *testing.T) {
	srv, gs := newBoard(t, Snapshot{Incidents: sample(), UpdatedAt: now}, &fakeFetcher{})
	disk, _ := gs.Add("Disk", "disk *")
	cloud, _ := gs.Add("Cloud", "*5xx*|*cert*")
	empty, _ := gs.Add("Empty", "nothing matches this *")

	// Dragged on a page without Empty's tab: Cloud first, High before All.
	order := "g-" + cloud.ID + ",high,all,acknowledged,low,g-" + disk.ID
	req := httptest.NewRequest(http.MethodPost, "/settings/tabs", strings.NewReader(url.Values{"order": {order}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if rec, body := do(srv, req); rec.Code != http.StatusNoContent {
		t.Fatalf("status %d: %s", rec.Code, body)
	}
	if got, want := strings.Join(gs.tabOrder, ","), order+",g-"+empty.ID; got != want {
		t.Errorf("saved %s, want %s", got, want)
	}

	// The page shows that order; a group added later gets its tab at the end.
	db, _ := gs.Add("Database", "db *")
	_, html := do(srv, httptest.NewRequest(http.MethodGet, "/?groups=tabs", nil))
	var tabs []string
	for _, m := range regexp.MustCompile(`data-tab-key="([^"]+)"`).FindAllStringSubmatch(html, -1) {
		tabs = append(tabs, m[1])
	}
	if got, want := strings.Join(tabs, ","), order+",g-"+db.ID; got != want {
		t.Errorf("tabs %s, want %s", got, want)
	}
	for _, want := range []string{
		`data-tab-key="all" draggable="true"`,
		`data-tab-key="g-` + cloud.ID + `" draggable="true"`,
		`title="Pattern: *5xx*|*cert*" draggable="false"`, // the link inside a group tab: the whole tab is dragged
	} {
		if !strings.Contains(html, want) {
			t.Errorf("missing %s", want)
		}
	}

	// Rows mode has the regular tabs only, in the same order.
	_, html = do(srv, httptest.NewRequest(http.MethodGet, "/?groups=rows", nil))
	tabs = nil
	for _, m := range regexp.MustCompile(`data-tab-key="([^"]+)"`).FindAllStringSubmatch(html, -1) {
		tabs = append(tabs, m[1])
	}
	if got := strings.Join(tabs, ","); got != "high,all,acknowledged,low" {
		t.Errorf("rows mode tabs %s", got)
	}
}
