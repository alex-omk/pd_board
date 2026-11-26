// Package profiles keeps each user's board settings in SQLite: their own
// incident groups, whether groups are shown as tabs or rows, the order of
// the tabs, their time zone and so on. Nothing is shared between users. A
// user is identified per sign-in method ("local:…", "oidc:…",
// "pagerduty:…"), so the same person signing in two ways has two profiles.
// No PagerDuty credentials are stored here.
package profiles

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"

	_ "modernc.org/sqlite" // pure-Go SQLite, works with CGO_ENABLED=0

	"pdboard/internal/groups"
)

const (
	ModeTabs = "tabs"
	ModeRows = "rows"

	// MaxGroups caps one user's groups.
	MaxGroups = 200
	opTimeout = 5 * time.Second
)

// ErrTooManyGroups is returned by Add when the user already has MaxGroups.
var ErrTooManyGroups = fmt.Errorf("you can have at most %d groups", MaxGroups)

// migrations upgrade the schema one step each; PRAGMA user_version is the
// number of steps applied.
var migrations = []string{
	`CREATE TABLE profiles (
		user_key   TEXT PRIMARY KEY,           -- "<sign-in method>:<user id>"
		name       TEXT NOT NULL DEFAULT '',   -- display name, for people reading the DB
		group_mode TEXT NOT NULL DEFAULT 'tabs' CHECK (group_mode IN ('tabs', 'rows')),
		created_at TEXT NOT NULL,
		updated_at TEXT NOT NULL
	);
	CREATE TABLE groups (
		user_key   TEXT NOT NULL REFERENCES profiles(user_key) ON DELETE CASCADE,
		id         TEXT NOT NULL,
		name       TEXT NOT NULL,
		pattern    TEXT NOT NULL,
		created_at TEXT NOT NULL,
		PRIMARY KEY (user_key, id)
	);`,
	// IANA time zone picked by the user; '' = Auto (the browser's zone).
	`ALTER TABLE profiles ADD COLUMN timezone TEXT NOT NULL DEFAULT '';`,
	// Rows per page in the incident table, and the on-call schedule shown in
	// the sidebar ('' = the first one).
	`ALTER TABLE profiles ADD COLUMN page_size INTEGER NOT NULL DEFAULT 20;
	ALTER TABLE profiles ADD COLUMN oncall_schedule TEXT NOT NULL DEFAULT '';`,
	// Teams shown: '' = default (the user's own teams, else all), 'all',
	// 'mine', or comma-separated team IDs.
	`ALTER TABLE profiles ADD COLUMN teams TEXT NOT NULL DEFAULT '';`,
	// The "Assigned to" filter: JSON [{"id","name"}] (the board's format),
	// '' = everyone.
	`ALTER TABLE profiles ADD COLUMN assignees TEXT NOT NULL DEFAULT '';`,
	// The order the user dragged the tabs into: comma-separated tab keys
	// ("all", "high", "g-<group id>"…), '' = the default order.
	`ALTER TABLE profiles ADD COLUMN tab_order TEXT NOT NULL DEFAULT '';`,
}

type DB struct {
	sql  *sql.DB
	path string
	now  func() time.Time
}

// Open opens (creating if needed) the SQLite database at path and brings its
// schema up to date. An empty path keeps everything in memory.
func Open(path string) (*DB, error) {
	pragmas := "_pragma=foreign_keys(1)&_pragma=busy_timeout(5000)"
	dsn := "file::memory:?" + pragmas
	if path != "" {
		dsn = "file:" + (&url.URL{Path: path}).EscapedPath() + "?" + pragmas + "&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("profiles: %w", err)
	}
	// One connection: writes are rare and tiny, and an in-memory database
	// lives exactly as long as its connection.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(0)
	d := &DB{sql: db, path: path, now: time.Now}
	if err := d.migrate(); err != nil {
		db.Close()
		return nil, fmt.Errorf("profiles: %s: %w", cmpOr(path, "memory"), err)
	}
	return d, nil
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func (d *DB) migrate() error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	var version int
	if err := d.sql.QueryRowContext(ctx, "PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	if version > len(migrations) {
		return fmt.Errorf("database schema version %d is newer than this pd_board (%d)", version, len(migrations))
	}
	for i := version; i < len(migrations); i++ {
		tx, err := d.sql.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, migrations[i]); err != nil {
			tx.Rollback()
			return fmt.Errorf("migration %d: %w", i+1, err)
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf("PRAGMA user_version = %d", i+1)); err != nil {
			tx.Rollback()
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

func (d *DB) Close() error { return d.sql.Close() }

// Persistent reports whether profiles survive a restart.
func (d *DB) Persistent() bool { return d.path != "" }

// For returns the profile of one user. Nothing is written until the user
// changes something.
func (d *DB) For(key, name string) *Profile { return &Profile{d: d, key: key, name: name} }

// Profile is one user's settings.
type Profile struct {
	d    *DB
	key  string
	name string
}

func (p *Profile) ctx() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), opTimeout)
}

func (p *Profile) stamp() string { return p.d.now().UTC().Format(time.RFC3339Nano) }

// ensure creates the profile row (or refreshes its name) inside tx.
func (p *Profile) ensure(ctx context.Context, tx *sql.Tx) error {
	now := p.stamp()
	_, err := tx.ExecContext(ctx, `INSERT INTO profiles (user_key, name, created_at, updated_at) VALUES (?, ?, ?, ?)
		ON CONFLICT (user_key) DO UPDATE SET name = excluded.name, updated_at = excluded.updated_at`,
		p.key, p.name, now, now)
	return err
}

// All returns the user's groups in creation order.
func (p *Profile) All() ([]groups.Group, error) {
	ctx, cancel := p.ctx()
	defer cancel()
	rows, err := p.d.sql.QueryContext(ctx, `SELECT id, name, pattern, created_at FROM groups WHERE user_key = ? ORDER BY rowid`, p.key)
	if err != nil {
		return nil, fmt.Errorf("load groups: %w", err)
	}
	defer rows.Close()
	var out []groups.Group
	for rows.Next() {
		var id, name, pattern, created string
		if err := rows.Scan(&id, &name, &pattern, &created); err != nil {
			return nil, fmt.Errorf("load groups: %w", err)
		}
		at, _ := time.Parse(time.RFC3339Nano, created)
		g, err := groups.Restore(id, name, pattern, at)
		if err != nil {
			continue // a pattern this version can't compile: skip, don't break the board
		}
		out = append(out, g)
	}
	return out, rows.Err()
}

func (p *Profile) Add(name, pattern string) (groups.Group, error) {
	name, pattern, err := groups.Validate(name, pattern)
	if err != nil {
		return groups.Group{}, err
	}
	ctx, cancel := p.ctx()
	defer cancel()
	tx, err := p.d.sql.BeginTx(ctx, nil)
	if err != nil {
		return groups.Group{}, err
	}
	defer tx.Rollback()
	if err := p.ensure(ctx, tx); err != nil {
		return groups.Group{}, err
	}
	var n int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM groups WHERE user_key = ?`, p.key).Scan(&n); err != nil {
		return groups.Group{}, err
	}
	if n >= MaxGroups {
		return groups.Group{}, ErrTooManyGroups
	}
	now := p.d.now().UTC()
	id := groups.NewID()
	if _, err := tx.ExecContext(ctx, `INSERT INTO groups (user_key, id, name, pattern, created_at) VALUES (?, ?, ?, ?, ?)`,
		p.key, id, name, pattern, now.Format(time.RFC3339Nano)); err != nil {
		return groups.Group{}, fmt.Errorf("save group: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return groups.Group{}, fmt.Errorf("save group: %w", err)
	}
	return groups.Restore(id, name, pattern, now)
}

func (p *Profile) Update(id, name, pattern string) (groups.Group, error) {
	name, pattern, err := groups.Validate(name, pattern)
	if err != nil {
		return groups.Group{}, err
	}
	ctx, cancel := p.ctx()
	defer cancel()
	var created string
	err = p.d.sql.QueryRowContext(ctx, `UPDATE groups SET name = ?, pattern = ? WHERE user_key = ? AND id = ? RETURNING created_at`,
		name, pattern, p.key, id).Scan(&created)
	if errors.Is(err, sql.ErrNoRows) {
		return groups.Group{}, groups.ErrNotFound
	}
	if err != nil {
		return groups.Group{}, fmt.Errorf("save group: %w", err)
	}
	at, _ := time.Parse(time.RFC3339Nano, created)
	return groups.Restore(id, name, pattern, at)
}

func (p *Profile) Remove(id string) error {
	ctx, cancel := p.ctx()
	defer cancel()
	if _, err := p.d.sql.ExecContext(ctx, `DELETE FROM groups WHERE user_key = ? AND id = ?`, p.key, id); err != nil {
		return fmt.Errorf("delete group: %w", err)
	}
	return nil
}

// GroupMode is "tabs" (the default) or "rows".
func (p *Profile) GroupMode() (string, error) {
	ctx, cancel := p.ctx()
	defer cancel()
	var mode string
	err := p.d.sql.QueryRowContext(ctx, `SELECT group_mode FROM profiles WHERE user_key = ?`, p.key).Scan(&mode)
	if errors.Is(err, sql.ErrNoRows) {
		return ModeTabs, nil
	}
	if err != nil {
		return ModeTabs, fmt.Errorf("load settings: %w", err)
	}
	return mode, nil
}

func (p *Profile) SetGroupMode(mode string) error {
	if mode != ModeTabs && mode != ModeRows {
		return fmt.Errorf("unknown group mode %q", mode)
	}
	ctx, cancel := p.ctx()
	defer cancel()
	tx, err := p.d.sql.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := p.ensure(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE profiles SET group_mode = ? WHERE user_key = ?`, mode, p.key); err != nil {
		return fmt.Errorf("save settings: %w", err)
	}
	return tx.Commit()
}

// TimeZone is the IANA zone the user picked, or "" for Auto (the browser's).
func (p *Profile) TimeZone() (string, error) {
	ctx, cancel := p.ctx()
	defer cancel()
	var tz string
	err := p.d.sql.QueryRowContext(ctx, `SELECT timezone FROM profiles WHERE user_key = ?`, p.key).Scan(&tz)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("load settings: %w", err)
	}
	return tz, nil
}

// SetTimeZone saves an IANA zone name ("Europe/Kyiv", "UTC"), or "" for Auto.
func (p *Profile) SetTimeZone(tz string) error {
	if tz != "" {
		if _, err := time.LoadLocation(tz); err != nil || tz == "Local" {
			return fmt.Errorf("unknown time zone %q", tz)
		}
	}
	ctx, cancel := p.ctx()
	defer cancel()
	tx, err := p.d.sql.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := p.ensure(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE profiles SET timezone = ? WHERE user_key = ?`, tz, p.key); err != nil {
		return fmt.Errorf("save settings: %w", err)
	}
	return tx.Commit()
}

// Ping checks that the database answers (readiness probe).
func (d *DB) Ping(ctx context.Context) error {
	var one int
	return d.sql.QueryRowContext(ctx, "SELECT 1").Scan(&one)
}

// PageSizes are the allowed rows per page; DefaultPageSize is used until the
// user picks one.
var PageSizes = []int{10, 20, 50}

const DefaultPageSize = 20

// PageSize is the user's rows per page in the incident table.
func (p *Profile) PageSize() (int, error) {
	ctx, cancel := p.ctx()
	defer cancel()
	var n int
	err := p.d.sql.QueryRowContext(ctx, `SELECT page_size FROM profiles WHERE user_key = ?`, p.key).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return DefaultPageSize, nil
	}
	if err != nil {
		return DefaultPageSize, fmt.Errorf("load settings: %w", err)
	}
	if !slices.Contains(PageSizes, n) {
		return DefaultPageSize, nil
	}
	return n, nil
}

func (p *Profile) SetPageSize(n int) error {
	if !slices.Contains(PageSizes, n) {
		return fmt.Errorf("rows per page must be one of %v", PageSizes)
	}
	return p.setColumn("page_size", n)
}

// OnCallSchedule is the schedule ID shown in the on-call sidebar ("" = first).
func (p *Profile) OnCallSchedule() (string, error) {
	ctx, cancel := p.ctx()
	defer cancel()
	var id string
	err := p.d.sql.QueryRowContext(ctx, `SELECT oncall_schedule FROM profiles WHERE user_key = ?`, p.key).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("load settings: %w", err)
	}
	return id, nil
}

func (p *Profile) SetOnCallSchedule(id string) error { return p.setColumn("oncall_schedule", id) }

// setColumn writes one settings column (a fixed name, never user input).
func (p *Profile) setColumn(column string, value any) error {
	ctx, cancel := p.ctx()
	defer cancel()
	tx, err := p.d.sql.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := p.ensure(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE profiles SET `+column+` = ? WHERE user_key = ?`, value, p.key); err != nil {
		return fmt.Errorf("save settings: %w", err)
	}
	return tx.Commit()
}

var teamIDRe = regexp.MustCompile(`^[A-Za-z0-9]{1,32}$`)

// Teams is the user's team choice: "" (default), "all", "mine" or IDs "T1,T2".
func (p *Profile) Teams() (string, error) {
	ctx, cancel := p.ctx()
	defer cancel()
	var v string
	err := p.d.sql.QueryRowContext(ctx, `SELECT teams FROM profiles WHERE user_key = ?`, p.key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("load settings: %w", err)
	}
	return v, nil
}

// MaxAssigneesLen caps the saved "Assigned to" filter.
const MaxAssigneesLen = 32 << 10

// Assignees is the user's "Assigned to" filter as the board saved it.
func (p *Profile) Assignees() (string, error) {
	ctx, cancel := p.ctx()
	defer cancel()
	var v string
	err := p.d.sql.QueryRowContext(ctx, `SELECT assignees FROM profiles WHERE user_key = ?`, p.key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("load settings: %w", err)
	}
	return v, nil
}

func (p *Profile) SetAssignees(v string) error {
	if len(v) > MaxAssigneesLen {
		return errors.New("assignee filter too long")
	}
	return p.setColumn("assignees", v)
}

var tabKeyRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// maxTabKeys caps the saved tab order: every group plus the regular tabs.
const maxTabKeys = MaxGroups + 20

// TabOrder is the order the user put the tabs in (tab keys), nil = default.
func (p *Profile) TabOrder() ([]string, error) {
	ctx, cancel := p.ctx()
	defer cancel()
	var v string
	err := p.d.sql.QueryRowContext(ctx, `SELECT tab_order FROM profiles WHERE user_key = ?`, p.key).Scan(&v)
	if errors.Is(err, sql.ErrNoRows) || v == "" {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("load settings: %w", err)
	}
	return strings.Split(v, ","), nil
}

func (p *Profile) SetTabOrder(keys []string) error {
	if len(keys) > maxTabKeys {
		return errors.New("too many tabs")
	}
	for _, k := range keys {
		if !tabKeyRe.MatchString(k) {
			return fmt.Errorf("invalid tab %q", k)
		}
	}
	return p.setColumn("tab_order", strings.Join(keys, ","))
}

func (p *Profile) SetTeams(v string) error {
	switch v {
	case "", "all", "mine":
	default:
		ids := strings.Split(v, ",")
		if len(ids) > 200 {
			return errors.New("too many teams")
		}
		for _, id := range ids {
			if !teamIDRe.MatchString(id) {
				return fmt.Errorf("invalid team ID %q", id)
			}
		}
	}
	return p.setColumn("teams", v)
}
