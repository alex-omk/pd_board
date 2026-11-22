// Command pdboard serves a web board of open PagerDuty incidents.
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
	_ "time/tzdata" // BOARD_TIMEZONE must work in minimal images without zoneinfo

	"pdboard/internal/auth"
	"pdboard/internal/board"
	"pdboard/internal/config"
	"pdboard/internal/metrics"
	"pdboard/internal/pagerduty"
	"pdboard/internal/probes"
	"pdboard/internal/profiles"
	"pdboard/internal/workspace"
)

func main() {
	log := slog.New(slog.NewTextHandler(os.Stdout, nil))

	if len(os.Args) > 1 && os.Args[1] == "healthcheck" {
		if err := healthcheck(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}

	if err := run(log); err != nil {
		log.Error("fatal", "err", err)
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	cfg, err := config.FromEnv()
	if err != nil {
		return err
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if cfg.IgnoredTeamIDs {
		log.Warn("PD_TEAM_IDS is ignored: each user picks teams in the board header; remove it from .env")
	}
	if cfg.IgnoredTimezone {
		log.Warn("BOARD_TIMEZONE is ignored: each user picks a time zone (or Auto, the browser's) in the board header; remove it from .env")
	}
	if cfg.IgnoredGroupsFile {
		log.Warn("GROUPS_FILE is ignored: groups are personal and stored per user in DB_FILE")
	}
	removeOldGroupFiles(cfg.DBFile, log)
	profileDB, err := profiles.Open(cfg.DBFile)
	if err != nil {
		return err
	}
	defer profileDB.Close()
	if !profileDB.Persistent() {
		log.Warn("DB_FILE is not set: user settings and groups are kept in memory and lost on restart")
	}

	if cfg.IgnoredAPIKey {
		log.Warn("PD_API_KEY in the environment is ignored: users enter a key after signing in and it is kept in memory only; remove it from .env")
	}

	secret, err := sessionSecret(cfg, log)
	if err != nil {
		return err
	}
	// The manager needs auth (who holds which credential) and auth needs the
	// manager (sweep boards on sign-out), so the latter is set after both exist.
	var boards *workspace.Manager
	authn, err := auth.New(auth.Options{
		LocalUser:     cfg.LocalUser,
		LocalPassword: cfg.LocalPassword,
		OIDC:          cfg.OIDC,
		PDOAuth:       cfg.PDOAuth,
		PDAPIURL:      cfg.APIURL,
		BoardURL:      cfg.BoardURL,
		Secret:        secret,
		TTL:           cfg.SessionTTL,
		Log:           log,
		CheckPDKey:    checkPDKey(cfg.APIURL),
		OnSignOut:     func() { boards.Sweep() },
	})
	if err != nil {
		return err
	}
	authn.Warmup(ctx)

	boards = workspace.New(workspace.Options{
		APIURL:       cfg.APIURL,
		PollInterval: cfg.PollInterval,
		FromEmail:    cfg.FromEmail,
		Location:     time.UTC, // only until the browser reports its zone
		Settings: func(r *http.Request) board.Settings {
			u, _ := auth.UserFrom(r.Context())
			return profileDB.For(u.Key(), u.Name)
		},
		Log:   log,
		Alive: authn.HasPDToken,
	})
	// Background work outlives the signal: it stops only after the HTTP
	// server has drained (see the end of run).
	bgCtx, stopBackground := context.WithCancel(context.Background())
	defer stopBackground()
	go boards.Run(bgCtx)

	probe := probes.New(log, probes.Check{Name: "database", Run: profileDB.Ping})
	metrics.Gauge("boards", "Boards running in memory (one per PagerDuty credential in use).", func() float64 { return float64(boards.Len()) })
	metrics.Gauge("pd_credentials", "Sessions holding a PagerDuty token or API key in memory.", func() float64 { return float64(authn.Credentials()) })

	static, err := board.StaticHandler()
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	authn.Register(mux)
	mux.Handle("GET /static/", static)
	mux.HandleFunc("GET /healthz", probe.Live) // Docker HEALTHCHECK
	mux.HandleFunc("GET /livez", probe.Live)
	mux.HandleFunc("GET /readyz", probe.Ready)
	mux.Handle("/", authn.Require(boards))
	// Rejects cross-site POSTs (CSRF) to the sign-in routes too.
	handler := metrics.Instrument(http.NewCrossOriginProtection().Handler(mux), func(r *http.Request) string {
		switch _, pattern := mux.Handler(r); pattern {
		case "/":
			if p := board.RoutePattern(r); p != "" {
				return p
			}
			return "other"
		case "":
			return "unmatched"
		default:
			return pattern
		}
	})
	srv := &http.Server{
		Addr:              fmt.Sprintf(":%d", cfg.BoardPort),
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	errCh := make(chan error, 2)
	metricsMux := http.NewServeMux()
	metricsMux.Handle("GET /metrics", metrics.Handler())
	metricsSrv := &http.Server{Addr: fmt.Sprintf(":%d", cfg.MetricsPort), Handler: metricsMux, ReadHeaderTimeout: 5 * time.Second}
	go func() {
		log.Info("metrics listening", "port", cfg.MetricsPort, "path", "/metrics")
		if err := metricsSrv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			errCh <- fmt.Errorf("metrics server: %w", err)
		}
	}()
	go func() {
		log.Info("pd_board listening", "port", cfg.BoardPort, "api", cfg.APIURL,
			"poll", cfg.PollInterval,
			"login_local", cfg.LocalEnabled(), "login_oidc", cfg.OIDC != nil, "login_pagerduty", cfg.PDOAuth != nil)
		errCh <- srv.ListenAndServe()
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}

	// Readiness fails first so Kubernetes stops sending traffic, then (after
	// SHUTDOWN_DELAY, for the endpoints to update) open requests finish.
	probe.Drain()
	log.Info("shutting down", "delay", cfg.ShutdownDelay)
	time.Sleep(cfg.ShutdownDelay)
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err = srv.Shutdown(shutdownCtx)
	metricsSrv.Shutdown(shutdownCtx)
	stopBackground()
	if err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// removeOldGroupFiles deletes the files of the old shared groups (and of
// even older features) next to the database.
func removeOldGroupFiles(dbFile string, log *slog.Logger) {
	if dbFile == "" {
		return
	}
	dir := filepath.Dir(dbFile)
	for _, name := range []string{"groups.json", "filters.json", "excludes.json"} {
		if err := os.Remove(filepath.Join(dir, name)); err == nil {
			log.Info("removed " + name + " (shared groups are gone; groups are per user now)")
		} else if !errors.Is(err, fs.ErrNotExist) {
			log.Warn("remove "+name, "err", err)
		}
	}
}

// checkPDKey asks PagerDuty whether an API key typed in on /pd-key can read
// incidents, and turns failures into a message for the user.
func checkPDKey(apiURL string) func(context.Context, string) error {
	return func(ctx context.Context, key string) error {
		err := pagerduty.NewClient(apiURL, key, nil).CheckAccess(ctx)
		var apiErr *pagerduty.APIError
		switch {
		case err == nil:
			return nil
		case errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusUnauthorized:
			return errors.New("PagerDuty rejected this key.")
		case errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusForbidden:
			return errors.New("This key isn't allowed to read incidents.")
		default:
			return fmt.Errorf("Couldn't check the key with PagerDuty: %v", err)
		}
	}
}

// sessionSecret returns the key that signs session cookies: SESSION_SECRET if
// set, otherwise a random key kept in session.key next to GROUPS_FILE so
// sessions survive restarts. Without a data directory the key lives in memory
// and everyone signs in again after a restart.
func sessionSecret(cfg config.Config, log *slog.Logger) ([]byte, error) {
	if cfg.SessionSecret != "" {
		return []byte(cfg.SessionSecret), nil
	}
	random := func() []byte {
		b := make([]byte, 32)
		rand.Read(b)
		return b
	}
	if cfg.DBFile == "" {
		log.Warn("SESSION_SECRET and DB_FILE are not set: users sign in again after every restart")
		return random(), nil
	}
	path := filepath.Join(filepath.Dir(cfg.DBFile), "session.key")
	if b, err := os.ReadFile(path); err == nil {
		if key, err := hex.DecodeString(strings.TrimSpace(string(b))); err == nil && len(key) >= 32 {
			return key, nil
		}
		log.Warn("ignoring malformed " + path + "; generating a new key")
	} else if !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	key := random()
	if err := os.WriteFile(path, []byte(hex.EncodeToString(key)+"\n"), 0o600); err != nil {
		log.Warn("couldn't save session key; users sign in again after a restart", "path", path, "err", err)
	} else {
		log.Info("generated session key", "path", path)
	}
	return key, nil
}

// healthcheck asks /livez on the local board port; for docker-compose's
// healthcheck, since the image has no curl/wget.
func healthcheck() error {
	port, err := config.Port(os.Getenv, "BOARD_PORT", config.DefaultBoardPort)
	if err != nil {
		return err
	}
	c := &http.Client{Timeout: 3 * time.Second}
	resp, err := c.Get(fmt.Sprintf("http://127.0.0.1:%d/livez", port))
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthz: HTTP %d", resp.StatusCode)
	}
	return nil
}
