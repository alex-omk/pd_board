package board

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"pdboard/internal/pagerduty"
)

// snoozeFake snoozes A (until today) and B (until Nov 28), finds C resolved
// and D not acknowledged, and is refused E.
type snoozeFake struct {
	reassignFake
	mu  sync.Mutex
	got []string // "A>4h0m0s"
}

func (f *snoozeFake) Snooze(_ context.Context, id string, d time.Duration) (pagerduty.Incident, error) {
	f.mu.Lock()
	f.got = append(f.got, id+">"+d.String())
	f.mu.Unlock()
	until := map[string]time.Time{
		"A": time.Date(2026, 11, 26, 13, 30, 0, 0, time.UTC), // 15:30 in Kyiv
		"B": time.Date(2026, 11, 28, 8, 0, 0, 0, time.UTC),
	}
	switch id {
	case "C":
		return pagerduty.Incident{}, ErrAlreadyResolved
	case "D":
		return pagerduty.Incident{ID: id, Status: pagerduty.StatusTriggered}, ErrNotAcknowledged
	case "E":
		return pagerduty.Incident{}, &pagerduty.APIError{StatusCode: 403, Message: "Access Denied"}
	}
	return pagerduty.Incident{ID: id, Status: pagerduty.StatusAcknowledged,
		PendingActions: []pagerduty.PendingAction{{Type: pagerduty.PendingUnacknowledge, At: until[id]}}}, nil
}

func TestSnoozeEndpoint(t *testing.T) {
	srv, gs := newBoard(t, Snapshot{Incidents: sample(), UpdatedAt: now}, &fakeFetcher{})
	fake := &snoozeFake{}
	srv.Actions = fake
	srv.now = func() time.Time { return time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC) }
	gs.tz = "Europe/Kyiv"

	post := func(form url.Values) (int, []snoozeResult, string) {
		rec, body := do(srv, postForm("/incidents/snooze", form))
		var res struct{ Results []snoozeResult }
		json.Unmarshal([]byte(body), &res)
		return rec.Code, res.Results, body
	}

	code, res, body := post(url.Values{"id": {"A", "B", "C", "D", "E"}, "duration": {"14400"}})
	if code != http.StatusOK || len(res) != 5 {
		t.Fatalf("snooze: %d %s", code, body)
	}
	if res[0].Status != "acknowledged" || res[0].Until != "15:30" || res[0].UntilISO != "2026-11-26T13:30:00Z" || res[1].Until != "Nov 28 10:00" {
		t.Errorf("A, B = %+v %+v", res[0], res[1])
	}
	if res[2].Status != "resolved" || res[2].Note != "already resolved" || res[2].Error != "" {
		t.Errorf("C = %+v", res[2])
	}
	if res[3].Status != "triggered" || !strings.Contains(res[3].Error, "Acknowledge it first") || !strings.Contains(res[4].Error, "Access Denied") {
		t.Errorf("D, E = %+v %+v", res[3], res[4])
	}
	slices.Sort(fake.got)
	if strings.Join(fake.got, " ") != "A>4h0m0s B>4h0m0s C>4h0m0s D>4h0m0s E>4h0m0s" {
		t.Errorf("calls = %v", fake.got)
	}

	for name, form := range map[string]url.Values{
		"no duration":  {"id": {"A"}},
		"zero":         {"id": {"A"}, "duration": {"0"}},
		"over 7 days":  {"id": {"A"}, "duration": {"604801"}},
		"not a number": {"id": {"A"}, "duration": {"1h"}},
		"no incidents": {"duration": {"3600"}},
		"bad incident": {"id": {"A B"}, "duration": {"3600"}},
	} {
		if code, _, body := post(form); code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, code, body)
		}
	}
	if code, _, body := post(url.Values{"id": {"A"}, "duration": {"604800"}}); code != http.StatusOK {
		t.Errorf("7 days: %d %s", code, body)
	}

	srv.Actions = nil
	if code, _, _ := post(url.Values{"id": {"A"}, "duration": {"3600"}}); code != http.StatusNotImplemented {
		t.Errorf("no actions: %d", code)
	}
}

// Acknowledged rows show until when PagerDuty triggers them again and offer
// Snooze; triggered rows have it hidden (it appears when acknowledged).
func TestSnoozeButtons(t *testing.T) {
	incs := sample()
	incs[1].PendingActions = []pagerduty.PendingAction{ // B, acknowledged
		{Type: "escalate", At: now.Add(10 * time.Minute)},
		{Type: pagerduty.PendingUnacknowledge, At: now.Add(2 * time.Hour)},
	}
	incs[0].PendingActions = []pagerduty.PendingAction{{Type: pagerduty.PendingUnacknowledge, At: now.Add(time.Hour)}} // A, triggered
	srv, gs := newBoard(t, Snapshot{Incidents: incs, UpdatedAt: now}, &fakeFetcher{})
	srv.now = func() time.Time { return now }
	_, html := do(srv, httptest.NewRequest(http.MethodGet, "/", nil))
	if strings.Contains(html, "snooze-btn") || strings.Contains(html, "snooze-pop-tpl") {
		t.Error("no Snooze without actions")
	}

	srv.Actions = &fakeActions{}
	_, html = do(srv, httptest.NewRequest(http.MethodGet, "/", nil))
	until := untilLabel(now.Add(2*time.Hour), srv.Location, now)
	for _, want := range []string{
		`id="snooze-pop-tpl"`, `class="act act-snooze snooze-btn bulk-snooze"`,
		`Acked<span class="until" title="PagerDuty triggers it again at this time"> · until <time datetime="` + now.Add(2*time.Hour).Format(time.RFC3339) + `">` + until + `</time>`,
	} {
		if !strings.Contains(html, want) {
			t.Errorf("page lacks %s", want)
		}
	}
	if n := strings.Count(html, `class="act act-snooze snooze-btn" aria-haspopup="menu" aria-expanded="false" hidden>`); n != 2 {
		t.Errorf("triggered rows (A, D) must have Snooze hidden: %d", n)
	}
	if n := strings.Count(html, `<span class="until"`); n != 1 {
		t.Errorf("only acknowledged incidents show until when: %d", n)
	}

	// Rows mode: the group row snoozes its acknowledged members; with none,
	// it has no Snooze, like a triggered row.
	gs.Add("Databases", "db *|*5xx*") // DB down (triggered) + API 5xx (acknowledged)
	gs.Add("Certs", "cert *")         // Cert expiry (triggered)
	_, html = do(srv, httptest.NewRequest(http.MethodGet, "/?groups=rows", nil))
	if !strings.Contains(html, `group-snooze" aria-haspopup="menu" aria-expanded="false"><svg`) || !strings.Contains(html, `<span class="act-label">Snooze</span> <span class="bulk-n">1</span>`) {
		t.Error("group row must offer Snooze 1")
	}
	if !strings.Contains(html, `group-snooze" aria-haspopup="menu" aria-expanded="false" hidden><svg`) {
		t.Error("a group with nothing acknowledged must have Snooze hidden")
	}
}

func TestUntilLabel(t *testing.T) {
	kyiv, _ := time.LoadLocation("Europe/Kyiv")
	at := time.Date(2026, 11, 26, 21, 30, 0, 0, time.UTC) // 23:30 in Kyiv
	for _, c := range []struct {
		now  time.Time
		loc  *time.Location
		want string
	}{
		{time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC), kyiv, "23:30"},
		{time.Date(2026, 11, 26, 22, 30, 0, 0, time.UTC), kyiv, "Nov 26 23:30"}, // already Nov 27 in Kyiv
		{time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC), time.UTC, "21:30"},
	} {
		if got := untilLabel(at, c.loc, c.now); got != c.want {
			t.Errorf("untilLabel(%v, %v) = %q, want %q", c.now, c.loc, got, c.want)
		}
	}
}
