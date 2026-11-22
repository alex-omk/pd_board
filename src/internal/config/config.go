// Package config loads pd_board settings from environment variables.
package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"
)

const (
	DefaultAPIURL       = "https://api.pagerduty.com"
	DefaultListenAddr   = ":8080"
	DefaultPollInterval = 30 * time.Second
	MinPollInterval     = 5 * time.Second
)

type Config struct {
	// PD_API_KEY is not read: users who sign in with a password or OIDC enter
	// a key in the browser after signing in, and it is kept in memory only.
	IgnoredAPIKey bool           // PD_API_KEY is set in the environment (ignored, warned about)
	APIURL        string         // PD_API_URL
	TeamIDs       []string       // PD_TEAM_IDS, comma/space separated
	PollInterval  time.Duration  // PD_POLL_INTERVAL
	ListenAddr    string         // LISTEN_ADDR
	Location      *time.Location // BOARD_TIMEZONE
	GroupsFile    string         // GROUPS_FILE; empty = keep groups in memory only
	FromEmail     string         // PD_FROM_EMAIL; only needed with an account-level API key

	// Sign-in. At least one method must be configured; with both, the login
	// page offers both.
	LocalUser     string        // BOARD_USERNAME
	LocalPassword string        // BOARD_PASSWORD
	OIDC          *OIDC         // OIDC_* ; nil = no OIDC sign-in
	PDOAuth       *PDOAuth      // PD_OAUTH_* ; nil = no "Sign in with PagerDuty"
	BoardURL      string        // BOARD_URL, public URL of the board (required with OIDC)
	SessionSecret string        // SESSION_SECRET; empty = generated and kept next to GROUPS_FILE
	SessionTTL    time.Duration // SESSION_TTL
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
// resolve) and users.read for GET /users/me (who signed in).
var PDOAuthScopes = []string{"incidents.read", "incidents.write", "users.read"}

// LocalEnabled reports whether login with BOARD_USERNAME/BOARD_PASSWORD is on.
func (c Config) LocalEnabled() bool { return c.LocalUser != "" && c.LocalPassword != "" }

const (
	DefaultSessionTTL   = 12 * time.Hour
	MinSessionTTL       = 5 * time.Minute
	MinSessionSecretLen = 32
	DefaultProviderName = "Authentik"
)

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
		IgnoredAPIKey: strings.TrimSpace(getenv("PD_API_KEY")) != "",
		APIURL:        strings.TrimRight(get("PD_API_URL", DefaultAPIURL), "/"),
		TeamIDs:       SplitList(getenv("PD_TEAM_IDS")),
		ListenAddr:    get("LISTEN_ADDR", DefaultListenAddr),
		GroupsFile:    strings.TrimSpace(getenv("GROUPS_FILE")),
		FromEmail:     strings.TrimSpace(getenv("PD_FROM_EMAIL")),
	}

	var errs []error
	if c.FromEmail != "" && !strings.Contains(c.FromEmail, "@") {
		errs = append(errs, errors.New("PD_FROM_EMAIL must be an email address"))
	}

	interval, err := time.ParseDuration(get("PD_POLL_INTERVAL", DefaultPollInterval.String()))
	switch {
	case err != nil:
		errs = append(errs, fmt.Errorf("PD_POLL_INTERVAL: %w", err))
	case interval < MinPollInterval:
		errs = append(errs, fmt.Errorf("PD_POLL_INTERVAL must be at least %s", MinPollInterval))
	}
	c.PollInterval = interval

	loc, err := time.LoadLocation(get("BOARD_TIMEZONE", "UTC"))
	if err != nil {
		errs = append(errs, fmt.Errorf("BOARD_TIMEZONE: %w", err))
	}
	c.Location = loc

	errs = append(errs, loadAuth(&c, getenv, get)...)
	return c, errors.Join(errs...)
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
		var missing []string
		for k, v := range map[string]string{"OIDC_ISSUER": issuer, "OIDC_CLIENT_ID": clientID, "OIDC_CLIENT_SECRET": secret, "BOARD_URL": c.BoardURL} {
			if v == "" {
				missing = append(missing, k)
			}
		}
		if len(missing) > 0 {
			slices.Sort(missing)
			errs = append(errs, fmt.Errorf("OIDC sign-in also needs %s", strings.Join(missing, ", ")))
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
		var missing []string
		for k, v := range map[string]string{"PD_OAUTH_CLIENT_ID": pdID, "PD_OAUTH_CLIENT_SECRET": pdSecret, "BOARD_URL": c.BoardURL} {
			if v == "" {
				missing = append(missing, k)
			}
		}
		if len(missing) > 0 {
			slices.Sort(missing)
			errs = append(errs, fmt.Errorf("PagerDuty sign-in also needs %s", strings.Join(missing, ", ")))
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
	ttl, err := time.ParseDuration(get("SESSION_TTL", DefaultSessionTTL.String()))
	switch {
	case err != nil:
		errs = append(errs, fmt.Errorf("SESSION_TTL: %w", err))
	case ttl < MinSessionTTL:
		errs = append(errs, fmt.Errorf("SESSION_TTL must be at least %s", MinSessionTTL))
	}
	c.SessionTTL = ttl
	return errs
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
