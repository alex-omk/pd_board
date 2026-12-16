package config

import (
	"maps"
	"slices"
	"testing"
	"time"
)

func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

func TestLoad(t *testing.T) {
	c, err := load(env(map[string]string{
		"PD_API_URL":       "https://api.eu.pagerduty.com/",
		"PD_POLL_INTERVAL": "1m",
		"BOARD_USERNAME":   "oncall",
		"BOARD_PASSWORD":   "pw",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if c.APIURL != "https://api.eu.pagerduty.com" || c.PollInterval != time.Minute ||
		c.BoardPort != DefaultBoardPort || c.MetricsPort != DefaultMetricsPort {
		t.Errorf("unexpected config %+v", c)
	}
}

func TestLoadErrors(t *testing.T) {
	base := func(extra map[string]string) func(string) string {
		m := map[string]string{"BOARD_USERNAME": "u", "BOARD_PASSWORD": "p"}
		maps.Copy(m, extra)
		return env(m)
	}
	if _, err := load(env(nil)); err == nil {
		t.Error("no sign-in configured must fail")
	}
	if _, err := load(base(map[string]string{"PD_POLL_INTERVAL": "1s"})); err == nil {
		t.Error("too short interval must fail")
	}
}

func TestLoadAuth(t *testing.T) {
	c, err := load(env(map[string]string{"BOARD_USERNAME": " oncall ", "BOARD_PASSWORD": " p w "}))
	if err != nil {
		t.Fatal(err)
	}
	if !c.LocalEnabled() || c.LocalUser != "oncall" || c.LocalPassword != " p w " || c.OIDC != nil || c.SessionTTL != DefaultSessionTTL {
		t.Errorf("local only: %+v", c)
	}

	c, err = load(env(map[string]string{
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
		if _, err := load(env(m)); err == nil {
			t.Errorf("%s: want error", name)
		}
	}
}

func TestLoadPDOAuth(t *testing.T) {
	c, err := load(env(map[string]string{
		"PD_OAUTH_CLIENT_ID": "cid", "PD_OAUTH_CLIENT_SECRET": "sec", "BOARD_URL": "http://127.0.0.1:8080",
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

func TestLoadPorts(t *testing.T) {
	c, err := load(env(map[string]string{"BOARD_USERNAME": "u", "BOARD_PASSWORD": "p"}))
	if err != nil || c.BoardPort != 8080 || c.MetricsPort != 9090 {
		t.Fatalf("defaults: %+v %v", c, err)
	}
	c, err = load(env(map[string]string{"BOARD_USERNAME": "u", "BOARD_PASSWORD": "p", "BOARD_PORT": " 3000 ", "METRICS_PORT": "3001"}))
	if err != nil || c.BoardPort != 3000 || c.MetricsPort != 3001 {
		t.Fatalf("3000/3001: %+v %v", c, err)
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
}

func TestLoadRedirector(t *testing.T) {
	with := func(extra map[string]string) (Config, error) {
		m := map[string]string{"BOARD_USERNAME": "u", "BOARD_PASSWORD": "p"}
		maps.Copy(m, extra)
		return load(env(m))
	}
	c, err := with(nil)
	if err != nil || c.Redirector != nil {
		t.Errorf("unset: redirector = %+v, err %v", c.Redirector, err)
	}
	c, err = with(map[string]string{"REDIRECTOR_URL": " http://pd-redirector:8080/ ", "REDIRECTOR_TOKEN": "t"})
	if err != nil || c.Redirector == nil || *c.Redirector != (Redirector{URL: "http://pd-redirector:8080", Token: "t"}) {
		t.Errorf("set: redirector = %+v, err %v", c.Redirector, err)
	}
	for _, bad := range []map[string]string{
		{"REDIRECTOR_URL": "http://pd-redirector:8080"},
		{"REDIRECTOR_TOKEN": "t"},
		{"REDIRECTOR_URL": "pd-redirector:8080", "REDIRECTOR_TOKEN": "t"},
		{"REDIRECTOR_URL": "ftp://pd-redirector", "REDIRECTOR_TOKEN": "t"},
	} {
		if _, err := with(bad); err == nil {
			t.Errorf("%v must fail", bad)
		}
	}
}
