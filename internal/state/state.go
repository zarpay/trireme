package state

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"
)

const schema = `
CREATE TABLE IF NOT EXISTS machines (
	name          TEXT PRIMARY KEY,
	provider      TEXT NOT NULL,
	type          TEXT NOT NULL,
	config_source TEXT NOT NULL DEFAULT '',
	state         TEXT NOT NULL,
	created_at    TEXT NOT NULL,
	updated_at    TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS events (
	id       INTEGER PRIMARY KEY,
	at       TEXT NOT NULL,
	kind     TEXT NOT NULL,
	work     TEXT NOT NULL DEFAULT '',
	machine  TEXT NOT NULL DEFAULT '',
	provider TEXT NOT NULL DEFAULT '',
	type     TEXT NOT NULL DEFAULT '',
	detail   TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS events_by_work ON events (work, id);
CREATE TRIGGER IF NOT EXISTS events_no_update BEFORE UPDATE ON events
BEGIN SELECT RAISE(ABORT, 'events are append-only'); END;
CREATE TRIGGER IF NOT EXISTS events_no_delete BEFORE DELETE ON events
BEGIN SELECT RAISE(ABORT, 'events are append-only'); END;

CREATE TABLE IF NOT EXISTS last_pass (
	id      INTEGER PRIMARY KEY CHECK (id = 1),
	at      TEXT NOT NULL,
	dry_run INTEGER NOT NULL,
	waiting TEXT NOT NULL
);
`

type Store struct {
	db *sql.DB
}

type Event struct {
	At       time.Time
	Kind     string
	Work     string
	Machine  string
	Provider string
	Type     string
	Detail   string
}

type Pass struct {
	At      time.Time `json:"-"`
	DryRun  bool      `json:"-"`
	Waiting []Waiting `json:"waiting"`
}

type Waiting struct {
	Work         string    `json:"work"`
	Source       string    `json:"source"`
	Cores        int       `json:"cores"`
	MemoryMB     int       `json:"memory_mb"`
	Traits       []string  `json:"traits"`
	WaitingSince time.Time `json:"waiting_since"`
	Outcome      string    `json:"outcome"`
}

func Open(path string) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("creating state folder: %w", err)
	}
	dsn := (&url.URL{
		Scheme:   "file",
		Path:     path,
		RawQuery: "_pragma=busy_timeout(5000)&_pragma=journal_mode(WAL)",
	}).String()
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("opening %s: %w", path, err)
	}
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, fmt.Errorf("preparing %s: %w", path, err)
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) Record(ctx context.Context, e Event) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO events (at, kind, work, machine, provider, type, detail) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		formatTime(e.At), e.Kind, e.Work, e.Machine, e.Provider, e.Type, e.Detail)
	if err != nil {
		return fmt.Errorf("recording %s event: %w", e.Kind, err)
	}
	return nil
}

func (s *Store) LastEventFor(ctx context.Context, work string) (Event, bool, error) {
	rows, err := s.query(ctx, `WHERE work = ? ORDER BY id DESC LIMIT 1`, work)
	if err != nil || len(rows) == 0 {
		return Event{}, false, err
	}
	return rows[0], true, nil
}

func (s *Store) RecentEvents(ctx context.Context, limit int) ([]Event, error) {
	return s.query(ctx, `ORDER BY id DESC LIMIT ?`, limit)
}

func (s *Store) query(ctx context.Context, where string, args ...any) ([]Event, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT at, kind, work, machine, provider, type, detail FROM events `+where, args...)
	if err != nil {
		return nil, fmt.Errorf("reading events: %w", err)
	}
	defer rows.Close()
	events := []Event{}
	for rows.Next() {
		var e Event
		var at string
		if err := rows.Scan(&at, &e.Kind, &e.Work, &e.Machine, &e.Provider, &e.Type, &e.Detail); err != nil {
			return nil, fmt.Errorf("reading events: %w", err)
		}
		if e.At, err = parseTime(at); err != nil {
			return nil, fmt.Errorf("reading events: %w", err)
		}
		events = append(events, e)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading events: %w", err)
	}
	return events, nil
}

func (s *Store) SavePass(ctx context.Context, p Pass) error {
	waiting, err := json.Marshal(p)
	if err != nil {
		return fmt.Errorf("encoding pass: %w", err)
	}
	_, err = s.db.ExecContext(ctx,
		`INSERT INTO last_pass (id, at, dry_run, waiting) VALUES (1, ?, ?, ?)
		 ON CONFLICT (id) DO UPDATE SET at = excluded.at, dry_run = excluded.dry_run, waiting = excluded.waiting`,
		formatTime(p.At), p.DryRun, string(waiting))
	if err != nil {
		return fmt.Errorf("saving pass: %w", err)
	}
	return nil
}

func (s *Store) LastPass(ctx context.Context) (Pass, bool, error) {
	var at, waiting string
	var p Pass
	err := s.db.QueryRowContext(ctx, `SELECT at, dry_run, waiting FROM last_pass WHERE id = 1`).Scan(&at, &p.DryRun, &waiting)
	if errors.Is(err, sql.ErrNoRows) {
		return Pass{}, false, nil
	}
	if err != nil {
		return Pass{}, false, fmt.Errorf("reading last pass: %w", err)
	}
	if err := json.Unmarshal([]byte(waiting), &p); err != nil {
		return Pass{}, false, fmt.Errorf("reading last pass: %w", err)
	}
	if p.At, err = parseTime(at); err != nil {
		return Pass{}, false, fmt.Errorf("reading last pass: %w", err)
	}
	return p, true, nil
}

func (s *Store) PoolSize(ctx context.Context) (int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM machines WHERE state != 'retired'`).Scan(&n); err != nil {
		return 0, fmt.Errorf("counting machines: %w", err)
	}
	return n, nil
}

func formatTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

func parseTime(s string) (time.Time, error) {
	return time.Parse(time.RFC3339Nano, s)
}
