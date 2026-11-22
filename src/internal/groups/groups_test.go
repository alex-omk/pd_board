package groups

import (
	"path/filepath"
	"testing"
)

func TestSuggest(t *testing.T) {
	cases := []struct{ title, pattern, name string }{
		{"Disk usage 85% on logs-node-07", "Disk usage *% on logs-node-*", "Disk usage"},
		{"Postgres replica lag > 300s (db-replica-3)", "Postgres replica lag > * (db-replica-*)", "Postgres replica lag"},
		{"Certificate for status.example.com expires in 7 days", "Certificate for status.example.com expires in * days", "Certificate for status.example.com"},
		{"[FIRING:3] KubePodCrashLooping", "[FIRING:*] KubePodCrashLooping", "Group"},
		{"12345", "*", "Group"},
	}
	for _, c := range cases {
		p, n := Suggest(c.title)
		if p != c.pattern || n != c.name {
			t.Errorf("Suggest(%q) = %q, %q; want %q, %q", c.title, p, n, c.pattern, c.name)
		}
	}
}

func TestCompile(t *testing.T) {
	re, err := Compile("Disk usage *% on logs-node-*")
	if err != nil {
		t.Fatal(err)
	}
	for title, want := range map[string]bool{
		"Disk usage 85% on logs-node-07":        true,
		"disk USAGE 91% on logs-node-2":         true, // case-insensitive
		"Disk usage 85% on db-node-07":          false,
		"Alert: Disk usage 85% on logs-node-07": false, // whole title must match
	} {
		if got := re.MatchString(title); got != want {
			t.Errorf("match %q = %v, want %v", title, got, want)
		}
	}
	if re, _ := Compile("a.b (c)"); !re.MatchString("A.B (C)") || re.MatchString("axb (c)") {
		t.Error("regexp metacharacters must be literal")
	}
	if re, err := Compile("*aws*|*gcp*"); err != nil {
		t.Fatal(err)
	} else {
		for title, want := range map[string]bool{
			"AWS RDS CPU high":            true,
			"prod gcp-us-east1 node down": true,
			"Azure VM restarted":          false,
		} {
			if got := re.MatchString(title); got != want {
				t.Errorf("*aws*|*gcp* match %q = %v, want %v", title, got, want)
			}
		}
	}
	for _, bad := range []string{"", "  ", "*", "* * ", "*aws*|", "*aws*|*", "|*gcp*"} {
		if _, err := Compile(bad); err == nil {
			t.Errorf("Compile(%q) must fail", bad)
		}
	}
}

func TestStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "filters.json")
	s, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	a, err := s.Add("Disk usage", "Disk usage *")
	if err != nil || !ValidID(a.ID) {
		t.Fatalf("Add = %+v, %v", a, err)
	}
	b, _ := s.Add("Certs", "Certificate *")
	if _, err := s.Add("", "x*"); err == nil {
		t.Error("empty name must fail")
	}
	if _, err := s.Add("All", "*"); err == nil {
		t.Error("too broad pattern must fail")
	}

	again, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	all := again.All()
	if len(all) != 2 || all[0].ID != a.ID || all[1].ID != b.ID || !all[0].Matches("disk usage 85%") {
		t.Fatalf("reloaded = %+v", all)
	}

	if err := again.Remove(a.ID); err != nil {
		t.Fatal(err)
	}
	if third, _ := Open(path); len(third.All()) != 1 || third.All()[0].ID != b.ID {
		t.Fatalf("after remove = %+v", third.All())
	}
}

func TestUpdate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "groups.json")
	s, _ := Open(path)
	a, _ := s.Add("Disk", "Disk *")
	b, _ := s.Add("Certs", "Cert *")

	g, err := s.Update(a.ID, " Cloud ", "*aws*|*gcp*")
	if err != nil || g.Name != "Cloud" || g.Pattern != "*aws*|*gcp*" || !g.Matches("AWS RDS down") {
		t.Fatalf("Update = %+v, %v", g, err)
	}
	if _, err := s.Update(a.ID, "x", "*"); err == nil {
		t.Error("too broad pattern must fail")
	}
	if _, err := s.Update("deadbeef", "x", "x*"); err != ErrNotFound {
		t.Errorf("unknown id: %v", err)
	}

	again, _ := Open(path)
	all := again.All()
	if len(all) != 2 || all[0].ID != a.ID || all[0].Name != "Cloud" || !all[0].Matches("gcp node") || all[1].ID != b.ID {
		t.Fatalf("after reopen: %+v", all) // order kept, change persisted
	}
}
