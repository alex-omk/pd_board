// Package config loads pd_board settings from environment variables.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultAPIURL       = "https://api.pagerduty.com"
	DefaultBoardPort    = 8080
	DefaultMetricsPort  = 9090
	DefaultPollInterval = 30 * time.Second
	MinPollInterval     = 5 * time.Second
)

type Config struct {
	APIURL       string        // PD_API_URL
	PollInterval time.Duration // PD_POLL_INTERVAL
	BoardPort    int           // BOARD_PORT: the board, /livez, /readyz
	MetricsPort  int           // METRICS_PORT: Prometheus /metrics
	DBFile       string        // DB_FILE: SQLite with per-user settings; empty = in memory

	// Sign-in. At least one method must be configured; with both, the login
	// page offers both.
	LocalUser     string        // BOARD_USERNAME
	LocalPassword string        // BOARD_PASSWORD
	OIDC          *OIDC         // OIDC_* ; nil = no OIDC sign-in
	PDOAuth       *PDOAuth      // PD_OAUTH_* ; nil = no "Sign in with PagerDuty"
	BoardURL      string        // BOARD_URL, public URL of the board (required with OIDC)
	SessionSecret string        // SESSION_SECRET; empty = generated and kept next to DB_FILE
	SessionTTL    time.Duration // SESSION_TTL

	Redirector *Redirector // REDIRECTOR_URL + REDIRECTOR_TOKEN; nil = no "Redirect alerts" card
}

// Redirector is the pd-redirector service the "Redirect alerts" card talks
// to. The token stays on the server.
type Redirector struct {
	URL   string // REDIRECTOR_URL, its address without /api/v1
	Token string // REDIRECTOR_TOKEN, its API_TOKEN
}

// OIDC configures sign-in through an OpenID Connect provider such as Authentik.
type OIDC struct {
	Issuer       string   // OIDC_ISSUER, exactly as in the provider's discovery document
	ClientID     string   // OIDC_CLIENT_ID
	ClientSecret string   // OIDC_CLIENT_SECRET
	ProviderName string   // OIDC_PROVIDER_NAME, shown on the login button
	Scopes       []string // OIDC_SCOPES
	RedirectURL  string   // BOARD_URL + /auth/callback
}

// PDOAuth configures "Sign in with PagerDuty": a PagerDuty Scoped OAuth app
// whose user token is used for that user's Acknowledge/Resolve.
type PDOAuth struct {
	ClientID     string   // PD_OAUTH_CLIENT_ID
	ClientSecret string   // PD_OAUTH_CLIENT_SECRET
	BaseURL      string   // PD_OAUTH_URL, the PagerDuty identity server
	Scopes       []string // fixed: what the board needs
	RedirectURL  string   // BOARD_URL + /auth/pagerduty/callback
}

const DefaultPDOAuthURL = "https://identity.pagerduty.com"

// PDOAuthScopes are the app's scopes: incidents (details modal, acknowledge,
// resolve), users.read for GET /users/me (who signed in), and oncalls.read,
// schedules.read, escalation_policies.read for the on-call sidebar.
var PDOAuthScopes = []string{"incidents.read", "incidents.write", "users.read", "oncalls.read", "schedules.read", "escalation_policies.read", "teams.read"}

// LocalEnabled reports whether login with BOARD_USERNAME/BOARD_PASSWORD is on.
func (c Config) LocalEnabled() bool { return c.LocalUser != "" && c.LocalPassword != "" }

const (
	DefaultSessionTTL   = 12 * time.Hour
	MinSessionTTL       = 5 * time.Minute
	MinSessionSecretLen = 32
	DefaultProviderName = "Authentik"
)

// Port reads a port number (1-65535) from the environment, def if unset.
func Port(getenv func(string) string, key string, def int) (int, error) {
	v := strings.TrimSpace(getenv(key))
	if v == "" {
		return def, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > 65535 {
		return def, fmt.Errorf("%s must be a port number (1-65535), e.g. %d; got %q", key, def, v)
	}
	return n, nil
}

// FromEnv reads the configuration from the process environment.
func FromEnv() (Config, error) {
	return load(os.Getenv)
}

func load(getenv func(string) string) (Config, error) {
	get := func(key, def string) string {
		if v := strings.TrimSpace(getenv(key)); v != "" {
			return v
		}
		return def
	}

	c := Config{
		APIURL: strings.TrimRight(get("PD_API_URL", DefaultAPIURL), "/"),
		DBFile: strings.TrimSpace(getenv("DB_FILE")),
	}

	var errs []error
	var err error
	if c.PollInterval, err = durationAtLeast(get, "PD_POLL_INTERVAL", DefaultPollInterval, MinPollInterval); err != nil {
		errs = append(errs, err)
	}
	if c.BoardPort, err = Port(getenv, "BOARD_PORT", DefaultBoardPort); err != nil {
		errs = append(errs, err)
	}
	if c.MetricsPort, err = Port(getenv, "METRICS_PORT", DefaultMetricsPort); err != nil {
		errs = append(errs, err)
	}
	if c.BoardPort == c.MetricsPort {
		errs = append(errs, fmt.Errorf("BOARD_PORT and METRICS_PORT must differ (both %d)", c.BoardPort))
	}

	errs = append(errs, loadAuth(&c, getenv, get)...)
	errs = append(errs, loadRedirector(&c, getenv)...)
	return c, errors.Join(errs...)
}

func loadRedirector(c *Config, getenv func(string) string) []error {
	addr := strings.TrimRight(strings.TrimSpace(getenv("REDIRECTOR_URL")), "/")
	token := strings.TrimSpace(getenv("REDIRECTOR_TOKEN"))
	if addr == "" && token == "" {
		return nil
	}
	if err := needAll("Redirect alerts", map[string]string{"REDIRECTOR_URL": addr, "REDIRECTOR_TOKEN": token}); err != nil {
		return []error{err}
	}
	if u, err := url.Parse(addr); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return []error{errors.New("REDIRECTOR_URL must be an absolute http(s) URL, e.g. http://pd-redirector:8080")}
	}
	c.Redirector = &Redirector{URL: addr, Token: token}
	return nil
}

func loadAuth(c *Config, getenv func(string) string, get func(key, def string) string) []error {
	var errs []error
	// Passwords are taken verbatim: spaces may be part of them.
	c.LocalUser = strings.TrimSpace(getenv("BOARD_USERNAME"))
	c.LocalPassword = getenv("BOARD_PASSWORD")
	if (c.LocalUser == "") != (c.LocalPassword == "") {
		errs = append(errs, errors.New("set both BOARD_USERNAME and BOARD_PASSWORD for local sign-in"))
	}

	c.BoardURL = strings.TrimRight(strings.TrimSpace(getenv("BOARD_URL")), "/")
	if c.BoardURL != "" {
		if u, err := url.Parse(c.BoardURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			errs = append(errs, errors.New("BOARD_URL must be an absolute http(s) URL, e.g. https://board.example.com"))
		} else if u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
			errs = append(errs, fmt.Errorf("BOARD_URL must be just the board's address without a path, e.g. %s://%s (callback paths are added automatically)", u.Scheme, u.Host))
		}
	}

	issuer := strings.TrimSpace(getenv("OIDC_ISSUER"))
	clientID := strings.TrimSpace(getenv("OIDC_CLIENT_ID"))
	secret := strings.TrimSpace(getenv("OIDC_CLIENT_SECRET"))
	if issuer != "" || clientID != "" || secret != "" {
		if err := needAll("OIDC sign-in", map[string]string{"OIDC_ISSUER": issuer, "OIDC_CLIENT_ID": clientID, "OIDC_CLIENT_SECRET": secret, "BOARD_URL": c.BoardURL}); err != nil {
			errs = append(errs, err)
		} else {
			scopes := SplitList(get("OIDC_SCOPES", "openid profile email"))
			if !slices.Contains(scopes, "openid") {
				scopes = append([]string{"openid"}, scopes...)
			}
			c.OIDC = &OIDC{
				Issuer:       issuer,
				ClientID:     clientID,
				ClientSecret: secret,
				ProviderName: get("OIDC_PROVIDER_NAME", DefaultProviderName),
				Scopes:       scopes,
				RedirectURL:  c.BoardURL + "/auth/callback",
			}
		}
	}

	pdID := strings.TrimSpace(getenv("PD_OAUTH_CLIENT_ID"))
	pdSecret := strings.TrimSpace(getenv("PD_OAUTH_CLIENT_SECRET"))
	if pdID != "" || pdSecret != "" {
		if err := needAll("PagerDuty sign-in", map[string]string{"PD_OAUTH_CLIENT_ID": pdID, "PD_OAUTH_CLIENT_SECRET": pdSecret, "BOARD_URL": c.BoardURL}); err != nil {
			errs = append(errs, err)
		} else {
			c.PDOAuth = &PDOAuth{
				ClientID:     pdID,
				ClientSecret: pdSecret,
				BaseURL:      strings.TrimRight(get("PD_OAUTH_URL", DefaultPDOAuthURL), "/"),
				Scopes:       slices.Clone(PDOAuthScopes),
				RedirectURL:  c.BoardURL + "/auth/pagerduty/callback",
			}
		}
	}

	if !c.LocalEnabled() && c.OIDC == nil && c.PDOAuth == nil && len(errs) == 0 {
		errs = append(errs, errors.New("no sign-in configured: set BOARD_USERNAME and BOARD_PASSWORD, and/or OIDC_ISSUER, OIDC_CLIENT_ID, OIDC_CLIENT_SECRET and BOARD_URL, and/or PD_OAUTH_CLIENT_ID, PD_OAUTH_CLIENT_SECRET and BOARD_URL"))
	}

	c.SessionSecret = strings.TrimSpace(getenv("SESSION_SECRET"))
	if c.SessionSecret != "" && len(c.SessionSecret) < MinSessionSecretLen {
		errs = append(errs, fmt.Errorf("SESSION_SECRET must be at least %d characters", MinSessionSecretLen))
	}
	var err error
	if c.SessionTTL, err = durationAtLeast(get, "SESSION_TTL", DefaultSessionTTL, MinSessionTTL); err != nil {
		errs = append(errs, err)
	}
	return errs
}

// needAll checks that a sign-in method has every variable it needs: the
// error names the empty ones, sorted so the message doesn't depend on map
// order. what names the method in the message.
func needAll(what string, vars map[string]string) error {
	var missing []string
	for k, v := range vars {
		if v == "" {
			missing = append(missing, k)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	slices.Sort(missing)
	return fmt.Errorf("%s also needs %s", what, strings.Join(missing, ", "))
}

// durationAtLeast reads a duration from the environment, def if unset, and
// checks that it is at least minimum. The parsed value is returned even with
// an error (0 when it doesn't parse).
func durationAtLeast(get func(key, def string) string, key string, def, minimum time.Duration) (time.Duration, error) {
	d, err := time.ParseDuration(get(key, def.String()))
	switch {
	case err != nil:
		return d, fmt.Errorf("%s: %w", key, err)
	case d < minimum:
		return d, fmt.Errorf("%s must be at least %s", key, minimum)
	}
	return d, nil
}

// SplitList splits a comma- or whitespace-separated list, dropping blanks and duplicates.
func SplitList(s string) []string {
	fields := strings.FieldsFunc(s, func(r rune) bool {
		return r == ',' || r == ';' || r == ' ' || r == '\t' || r == '\n'
	})
	seen := make(map[string]bool, len(fields))
	out := make([]string, 0, len(fields))
	for _, f := range fields {
		if !seen[f] {
			seen[f] = true
			out = append(out, f)
		}
	}
	return out
}
