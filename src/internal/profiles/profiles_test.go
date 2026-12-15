package profiles

import (
	"errors"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"pdboard/internal/groups"
)

func TestGroupsArePerUser(t *testing.T) {
	db, err := Open("")
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	olena := db.For("oidc:u-1", "Olena")
	taras := db.For("pagerduty:PU1", "Taras")

	a, err := olena.Add(" Cloud ", " *aws*|*gcp* ")
	if err != nil || !groups.ValidID(a.ID) || a.Name != "Cloud" || a.Pattern != "*aws*|*gcp*" || !a.Matches("AWS RDS down") {
		t.Fatalf("Add = %+v, %v", a, err)
	}
	b, _ := olena.Add("Disk", "Disk usage *")
	if _, err := olena.Add("", "x*"); err == nil {
		t.Error("empty name must fail")
	}
	if _, err := olena.Add("All", "*"); err == nil {
		t.Error("too broad pattern must fail")
	}

	got, err := olena.All()
	if err != nil || len(got) != 2 || got[0].ID != a.ID || got[1].ID != b.ID || !got[1].Matches("disk usage 91% on x") {
		t.Fatalf("olena = %+v, %v", got, err)
	}
	if got, _ := taras.All(); len(got) != 0 {
		t.Fatalf("taras must not see Olena's groups: %+v", got)
	}
	// Taras can't edit or delete Olena's group even knowing its ID.
	if _, err := taras.Update(a.ID, "Mine", "x*"); !errors.Is(err, groups.ErrNotFound) {
		t.Errorf("foreign update: %v", err)
	}
	taras.Remove(a.ID)
	if got, _ := olena.All(); len(got) != 2 {
		t.Error("foreign remove must not delete")
	}

	u, err := olena.Update(a.ID, "Clouds", "*azure*")
	if err != nil || u.Name != "Clouds" || !u.Matches("Azure VM") || u.CreatedAt.IsZero() {
		t.Fatalf("Update = %+v, %v", u, err)
	}
	if err := olena.Remove(b.ID); err != nil {
		t.Fatal(err)
	}
	if got, _ := olena.All(); len(got) != 1 || got[0].Name != "Clouds" {
		t.Fatalf("after update/remove: %+v", got)
	}
}

func TestGroupMode(t *testing.T) {
	db, _ := Open("")
	defer db.Close()
	p := db.For("local:oncall", "oncall")
	if m, err := p.GroupMode(); err != nil || m != ModeTabs {
		t.Fatalf("default = %q, %v", m, err)
	}
	if err := p.SetGroupMode(ModeRows); err != nil {
		t.Fatal(err)
	}
	if m, _ := p.GroupMode(); m != ModeRows {
		t.Errorf("mode = %q", m)
	}
	if m, _ := db.For("local:other", "").GroupMode(); m != ModeTabs {
		t.Error("another user keeps the default")
	}
	if err := p.SetGroupMode("columns"); err == nil {
		t.Error("unknown mode must fail")
	}
}

func TestPersistsAcrossReopen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pdboard.db")
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	p := db.For("oidc:u-1", "Olena")
	g, _ := p.Add("Cloud", "*aws*|*gcp*")
	p.SetGroupMode(ModeRows)
	db.Close()

	db, err = Open(path) // migrations are not re-applied
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	p = db.For("oidc:u-1", "Olena")
	got, _ := p.All()
	m, _ := p.GroupMode()
	if len(got) != 1 || got[0].ID != g.ID || m != ModeRows || !db.Persistent() {
		t.Fatalf("after reopen: %+v %q", got, m)
	}
}

func TestMaxGroups(t *testing.T) {
	db, _ := Open("")
	defer db.Close()
	p := db.For("local:oncall", "oncall")
	for range MaxGroups {
		if _, err := p.Add("G", "x*"); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := p.Add("G", "x*"); !errors.Is(err, ErrTooManyGroups) {
		t.Errorf("want ErrTooManyGroups, got %v", err)
	}
}

func TestConcurrentUse(t *testing.T) {
	db, _ := Open(filepath.Join(t.TempDir(), "pdboard.db"))
	defer db.Close()
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			p := db.For("local:u"+string(rune('a'+i)), "u")
			for range 10 {
				if _, err := p.Add("G", "x*"); err != nil {
					t.Error(err)
				}
				p.All()
			}
		})
	}
	wg.Wait()
}

func TestTimeZone(t *testing.T) {
	path := filepath.Join(t.TempDir(), "pdboard.db")
	db, _ := Open(path)
	p := db.For("local:oncall", "oncall")
	if tz, err := p.TimeZone(); err != nil || tz != "" {
		t.Fatalf("default = %q, %v (want Auto)", tz, err)
	}
	if err := p.SetTimeZone("America/New_York"); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"Mars/Base", "Local", "../etc/passwd"} {
		if err := p.SetTimeZone(bad); err == nil {
			t.Errorf("%q must be rejected", bad)
		}
	}
	if tz, _ := db.For("local:other", "").TimeZone(); tz != "" {
		t.Error("another user keeps Auto")
	}
	db.Close()

	db, _ = Open(path)
	defer db.Close()
	p = db.For("local:oncall", "oncall")
	if tz, _ := p.TimeZone(); tz != "America/New_York" {
		t.Errorf("after reopen = %q", tz)
	}
	if err := p.SetTimeZone(""); err != nil {
		t.Fatal(err)
	}
	if tz, _ := p.TimeZone(); tz != "" {
		t.Errorf("back to Auto = %q", tz)
	}
}

func TestPageSizeAndSchedule(t *testing.T) {
	db, _ := Open("")
	defer db.Close()
	p := db.For("local:oncall", "oncall")
	if n, err := p.PageSize(); err != nil || n != DefaultPageSize {
		t.Fatalf("default page size = %d, %v", n, err)
	}
	if err := p.SetPageSize(50); err != nil {
		t.Fatal(err)
	}
	if err := p.SetPageSize(30); err == nil {
		t.Error("30 is not an allowed page size")
	}
	if n, _ := p.PageSize(); n != 50 {
		t.Errorf("page size = %d", n)
	}
	if id, _ := p.OnCallSchedule(); id != "" {
		t.Errorf("default schedule = %q", id)
	}
	p.SetOnCallSchedule("PSCHED1")
	if id, _ := p.OnCallSchedule(); id != "PSCHED1" {
		t.Errorf("schedule = %q", id)
	}
	if n, _ := db.For("local:other", "").PageSize(); n != DefaultPageSize {
		t.Error("another user keeps the default")
	}
}

func TestTeamsSetting(t *testing.T) {
	db, _ := Open("")
	defer db.Close()
	p := db.For("local:oncall", "oncall")
	if v, _ := p.Teams(); v != "" {
		t.Fatalf("default = %q", v)
	}
	for _, ok := range []string{"all", "mine", "PT1,PT2", ""} {
		if err := p.SetTeams(ok); err != nil {
			t.Errorf("%q: %v", ok, err)
		}
	}
	p.SetTeams("PT1,PT2")
	if v, _ := p.Teams(); v != "PT1,PT2" {
		t.Errorf("teams = %q", v)
	}
	for _, bad := range []string{"PT1,,PT2", "x y", "PT1;drop"} {
		if err := p.SetTeams(bad); err == nil {
			t.Errorf("%q must be refused", bad)
		}
	}
}

func TestTabOrderSetting(t *testing.T) {
	db, _ := Open("")
	defer db.Close()
	p := db.For("local:oncall", "oncall")
	if v, err := p.TabOrder(); v != nil || err != nil {
		t.Fatalf("default = %v, %v", v, err)
	}
	want := []string{"high", "all", "g-4a1ae4aa", "acknowledged", "low"}
	if err := p.SetTabOrder(want); err != nil {
		t.Fatal(err)
	}
	if got, _ := p.TabOrder(); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("tab order = %v", got)
	}
	if got, _ := db.For("local:other", "").TabOrder(); got != nil {
		t.Error("another user keeps the default order")
	}
	for _, bad := range [][]string{{"all", ""}, {"a,b"}, {"x y"}, make([]string, maxTabKeys+1)} {
		if err := p.SetTabOrder(bad); err == nil {
			t.Errorf("%q must be refused", bad)
		}
	}
	if err := p.SetTabOrder(nil); err != nil {
		t.Fatal(err)
	}
	if got, _ := p.TabOrder(); got != nil {
		t.Errorf("cleared order = %v", got)
	}
	db.Close()
	if _, err := p.TabOrder(); err == nil {
		t.Error("a database error must be returned, not read as the default order")
	}
}

func TestAssigneesSetting(t *testing.T) {
	db, _ := Open("")
	defer db.Close()
	p := db.For("local:oncall", "oncall")
	if v, _ := p.Assignees(); v != "" {
		t.Fatalf("default = %q", v)
	}
	const v = `[{"id":"me"},{"id":"PU1","name":"Taras Shevchuk"}]`
	if err := p.SetAssignees(v); err != nil {
		t.Fatal(err)
	}
	if got, _ := p.Assignees(); got != v {
		t.Errorf("assignees = %q", got)
	}
	if got, _ := db.For("local:other", "").Assignees(); got != "" {
		t.Error("another user keeps everyone")
	}
	if err := p.SetAssignees(strings.Repeat("x", MaxAssigneesLen+1)); err == nil {
		t.Error("too long must be refused")
	}
}
