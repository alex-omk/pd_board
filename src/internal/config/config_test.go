package config

import (
	"slices"
	"testing"
	"time"
)

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestLoad(t *testing.T) {
	c, err := load(env(map[string]string{
		"PD_API_KEY":       " key ",
		"PD_TEAM_IDS":      "PABC123, PDEF456,,PABC123",
		"PD_API_URL":       "https://api.eu.pagerduty.com/",
		"PD_POLL_INTERVAL": "1m",
		"BOARD_TIMEZONE":   "Europe/Kyiv",
		"BOARD_USERNAME":   "oncall",
		"BOARD_PASSWORD":   "pw",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if !c.IgnoredAPIKey || c.APIURL != "https://api.eu.pagerduty.com" || c.PollInterval != time.Minute ||
		!c.IgnoredTimezone || c.BoardPort != DefaultBoardPort || c.MetricsPort != DefaultMetricsPort {
		t.Errorf("unexpected config %+v", c)
	}
	if !slices.Equal(c.TeamIDs, []string{"PABC123", "PDEF456"}) {
		t.Errorf("TeamIDs = %v", c.TeamIDs)
	}
}

func TestLoadErrors(t *testing.T) {
	base := func(extra map[string]string) func(string) string {
		m := map[string]string{"PD_API_KEY": "k", "BOARD_USERNAME": "u", "BOARD_PASSWORD": "p"}
		for k, v := range extra {
			m[k] = v
		}
		return env(m)
	}
	if _, err := load(env(nil)); err == nil {
		t.Error("no sign-in configured must fail")
	}
	if _, err := load(base(map[string]string{"PD_POLL_INTERVAL": "1s"})); err == nil {
		t.Error("too short interval must fail")
	}
	if _, err := load(base(map[string]string{"PD_FROM_EMAIL": "not-an-email"})); err == nil {
		t.Error("bad PD_FROM_EMAIL must fail")
	}
}

func TestLoadAuth(t *testing.T) {
	c, err := load(env(map[string]string{"PD_API_KEY": "k", "BOARD_USERNAME": " oncall ", "BOARD_PASSWORD": " p w "}))
	if err != nil {
		t.Fatal(err)
	}
	if !c.LocalEnabled() || c.LocalUser != "oncall" || c.LocalPassword != " p w " || c.OIDC != nil || c.SessionTTL != DefaultSessionTTL {
		t.Errorf("local only: %+v", c)
	}

	c, err = load(env(map[string]string{
		"PD_API_KEY":         "k",
		"OIDC_ISSUER":        "https://auth.example.com/application/o/pd-board/",
		"OIDC_CLIENT_ID":     "id",
		"OIDC_CLIENT_SECRET": "secret",
		"OIDC_SCOPES":        "profile email",
		"BOARD_URL":          "https://board.example.com/",
		"SESSION_TTL":        "8h",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.LocalEnabled() || c.OIDC == nil || c.SessionTTL != 8*time.Hour {
		t.Fatalf("oidc only: %+v", c)
	}
	o := c.OIDC
	if o.Issuer != "https://auth.example.com/application/o/pd-board/" || o.RedirectURL != "https://board.example.com/auth/callback" ||
		o.ProviderName != DefaultProviderName || !slices.Equal(o.Scopes, []string{"openid", "profile", "email"}) {
		t.Errorf("oidc: %+v", o)
	}
}

func TestLoadAuthErrors(t *testing.T) {
	cases := map[string]map[string]string{
		"nothing configured":  {},
		"username only":       {"BOARD_USERNAME": "u"},
		"password only":       {"BOARD_PASSWORD": "p"},
		"oidc without url":    {"OIDC_ISSUER": "https://a", "OIDC_CLIENT_ID": "i", "OIDC_CLIENT_SECRET": "s"},
		"oidc no secret":      {"OIDC_ISSUER": "https://a", "OIDC_CLIENT_ID": "i", "BOARD_URL": "https://b"},
		"bad board url":       {"BOARD_USERNAME": "u", "BOARD_PASSWORD": "p", "BOARD_URL": "board.example.com"},
		"board url with path": {"BOARD_USERNAME": "u", "BOARD_PASSWORD": "p", "BOARD_URL": "http://b.example/auth/pagerduty/callback"},
		"short secret":        {"BOARD_USERNAME": "u", "BOARD_PASSWORD": "p", "SESSION_SECRET": "short"},
		"short ttl":           {"BOARD_USERNAME": "u", "BOARD_PASSWORD": "p", "SESSION_TTL": "1m"},
		"pd oauth no url":     {"PD_OAUTH_CLIENT_ID": "i", "PD_OAUTH_CLIENT_SECRET": "s"},
		"pd oauth no secret":  {"PD_OAUTH_CLIENT_ID": "i", "BOARD_URL": "http://127.0.0.1:8080"},
	}
	for name, m := range cases {
		m["PD_API_KEY"] = "k"
		if _, err := load(env(m)); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
}

func TestLoadPDOAuth(t *testing.T) {
	c, err := load(env(map[string]string{
		"PD_API_KEY": "k", "PD_OAUTH_CLIENT_ID": "cid", "PD_OAUTH_CLIENT_SECRET": "sec", "BOARD_URL": "http://127.0.0.1:8080",
	}))
	if err != nil {
		t.Fatal(err)
	}
	p := c.PDOAuth
	if p == nil || p.ClientID != "cid" || p.BaseURL != DefaultPDOAuthURL || p.RedirectURL != "http://127.0.0.1:8080/auth/pagerduty/callback" ||
		!slices.Equal(p.Scopes, PDOAuthScopes) || c.LocalEnabled() || c.OIDC != nil {
		t.Errorf("pd oauth only: %+v %+v", c, p)
	}
}

func TestLoadProbesAndMetrics(t *testing.T) {
	c, err := load(env(map[string]string{"BOARD_USERNAME": "u", "BOARD_PASSWORD": "p"}))
	if err != nil || c.BoardPort != 8080 || c.MetricsPort != 9090 || c.ShutdownDelay != 0 {
		t.Fatalf("defaults: %+v %v", c, err)
	}
	c, err = load(env(map[string]string{"BOARD_USERNAME": "u", "BOARD_PASSWORD": "p", "BOARD_PORT": " 3000 ", "METRICS_PORT": "3001", "SHUTDOWN_DELAY": "5s"}))
	if err != nil || c.BoardPort != 3000 || c.MetricsPort != 3001 || c.ShutdownDelay != 5*time.Second {
		t.Fatalf("3000/3001/5s: %+v %v", c, err)
	}
	for _, bad := range []map[string]string{
		{"BOARD_PORT": ":8080"}, {"BOARD_PORT": "0"}, {"BOARD_PORT": "70000"}, {"METRICS_PORT": "metrics"},
		{"BOARD_PORT": "9000", "METRICS_PORT": "9000"},
	} {
		bad["BOARD_USERNAME"], bad["BOARD_PASSWORD"] = "u", "p"
		if _, err := load(env(bad)); err == nil {
			t.Errorf("%v must fail", bad)
		}
	}
	for _, bad := range []string{"soon", "-1s", "2m"} {
		if _, err := load(env(map[string]string{"BOARD_USERNAME": "u", "BOARD_PASSWORD": "p", "SHUTDOWN_DELAY": bad})); err == nil {
			t.Errorf("SHUTDOWN_DELAY=%s must fail", bad)
		}
	}
}
