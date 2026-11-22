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
	"net"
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
	"pdboard/internal/groups"
	"pdboard/internal/pagerduty"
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

	migrateFiltersFile(cfg.GroupsFile, log)
	groupStore, err := groups.Open(cfg.GroupsFile)
	if err != nil {
		return err
	}
	if !groupStore.Persistent() {
		log.Warn("GROUPS_FILE is not set: groups are kept in memory and lost on restart")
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
		TeamIDs:      cfg.TeamIDs,
		PollInterval: cfg.PollInterval,
		FromEmail:    cfg.FromEmail,
		Location:     cfg.Location,
		Groups:       groupStore,
		Log:          log,
		Alive:        authn.HasPDToken,
	})
	go boards.Run(ctx)

	static, err := board.StaticHandler()
	if err != nil {
		return err
	}
	mux := http.NewServeMux()
	authn.Register(mux)
	mux.Handle("GET /static/", static)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok\n")) })
	mux.Handle("/", authn.Require(boards))
	// Rejects cross-site POSTs (CSRF) to the sign-in routes too.
	handler := http.NewCrossOriginProtection().Handler(mux)
	srv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Info("pd_board listening", "addr", cfg.ListenAddr, "api", cfg.APIURL,
			"teams", cfg.TeamIDs, "poll", cfg.PollInterval, "tz", cfg.Location.String(),
			"login_local", cfg.LocalEnabled(), "login_oidc", cfg.OIDC != nil, "login_pagerduty", cfg.PDOAuth != nil)
		errCh <- srv.ListenAndServe()
	}()

	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}

	log.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// migrateFiltersFile renames filters.json (groups used to be called filters)
// to the groups file in the same directory, so existing groups survive the
// rename. A leftover excludes.json from the removed Exclude feature is deleted.
func migrateFiltersFile(groupsFile string, log *slog.Logger) {
	if groupsFile == "" {
		return
	}
	dir := filepath.Dir(groupsFile)
	old := filepath.Join(dir, "filters.json")
	if _, err := os.Stat(groupsFile); errors.Is(err, fs.ErrNotExist) {
		if _, err := os.Stat(old); err == nil {
			if err := os.Rename(old, groupsFile); err != nil {
				log.Warn("migrate filters.json", "err", err)
			} else {
				log.Info("migrated filters.json to " + groupsFile)
			}
		}
	}
	if err := os.Remove(filepath.Join(dir, "excludes.json")); err == nil {
		log.Info("removed excludes.json (Exclude feature was removed)")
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
	if cfg.GroupsFile == "" {
		log.Warn("SESSION_SECRET and GROUPS_FILE are not set: users sign in again after every restart")
		return random(), nil
	}
	path := filepath.Join(filepath.Dir(cfg.GroupsFile), "session.key")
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

// healthcheck probes /healthz on the local listener; used by the Docker
// HEALTHCHECK because the distroless image has no curl/wget.
func healthcheck() error {
	addr := os.Getenv("LISTEN_ADDR")
	if addr == "" {
		addr = config.DefaultListenAddr
	}
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	c := &http.Client{Timeout: 3 * time.Second}
	resp, err := c.Get("http://127.0.0.1:" + port + "/healthz")
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("healthz: HTTP %d", resp.StatusCode)
	}
	return nil
}
