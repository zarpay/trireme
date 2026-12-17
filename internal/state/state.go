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
	name        TEXT PRIMARY KEY,
	provider    TEXT NOT NULL,
	type        TEXT NOT NULL,
	provider_id TEXT NOT NULL DEFAULT '',
	config      TEXT NOT NULL DEFAULT '',
	state       TEXT NOT NULL,
	created_at  TEXT NOT NULL,
	updated_at  TEXT NOT NULL,
	busy_at     TEXT NOT NULL DEFAULT '',
	failed_at   TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS events (
	id       INTEGER PRIMARY KEY,
	at       TEXT NOT NULL,
	kind     TEXT NOT NULL,
	work     TEXT NOT NULL DEFAULT '',
	machine  TEXT NOT NULL DEFAULT '',
	provider TEXT NOT NULL DEFAULT '',
	type     TEXT NOT NULL DEFAULT '',
	config   TEXT NOT NULL DEFAULT '',
	detail   TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS events_by_work ON events (work, id);
CREATE TRIGGER IF NOT EXISTS events_no_update BEFORE UPDATE ON events
BEGIN SELECT RAISE(ABORT, 'events are append-only'); END;
CREATE TRIGGER IF NOT EXISTS events_no_delete BEFORE DELETE ON events
BEGIN SELECT RAISE(ABORT, 'events are append-only'); END;

CREATE TABLE IF NOT EXISTS provision_logs (
	id         INTEGER PRIMARY KEY,
	machine    TEXT NOT NULL,
	started_at TEXT NOT NULL,
	ended_at   TEXT NOT NULL,
	error      TEXT NOT NULL DEFAULT '',
	output     BLOB NOT NULL
);
CREATE INDEX IF NOT EXISTS provision_logs_by_machine ON provision_logs (machine, id);

CREATE TABLE IF NOT EXISTS last_pass (
	id      INTEGER PRIMARY KEY CHECK (id = 1),
	at      TEXT NOT NULL,
	dry_run INTEGER NOT NULL,
	waiting TEXT NOT NULL
);
`

// The columns machines() and query() read, which checkColumns requires.
const (
	machineColumns = "name, provider, type, provider_id, config, state, created_at, updated_at, busy_at, failed_at"
	eventColumns   = "at, kind, work, machine, provider, type, config, detail"
)

// migrations run in order on a database whose user_version is below their
// position, so a database from an older Trireme gains what it lacks.
var migrations = []string{}

// Machine states. Launching, provisioning, enlisting, draining and failed
// machines exist or may exist at the provider; retired ones are gone.
// Abandoned ones may exist, but Trireme no longer acts on them and they
// are not in the pool.
const (
	MachineLaunching    = "launching"
	MachineProvisioning = "provisioning"
	MachineEnlisting    = "enlisting"
	MachineReady        = "ready"
	MachineDraining     = "draining"
	MachineFailed       = "failed"
	MachineRetired      = "retired"
	MachineAbandoned    = "abandoned"
)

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
	// Config is the key of the machine config the event is about.
	Config string
	Detail string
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
	if err := prepare(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("preparing %s: %w", path, err)
	}
	if err := checkColumns(db); err != nil {
		db.Close()
		return nil, fmt.Errorf("%s was made by an unreleased build of Trireme (%w); delete it and start again", path, err)
	}
	return &Store{db: db}, nil
}

func prepare(db *sql.DB) error {
	if _, err := db.Exec(schema); err != nil {
		return err
	}
	var version int
	if err := db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		return err
	}
	for i := version; i < len(migrations); i++ {
		if _, err := db.Exec(migrations[i]); err != nil {
			return fmt.Errorf("migration %d: %w", i+1, err)
		}
		if _, err := db.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, i+1)); err != nil {
			return fmt.Errorf("migration %d: %w", i+1, err)
		}
	}
	return nil
}

// checkColumns refuses a database whose tables lack a column this build
// reads, as one from a build before the first release can.
func checkColumns(db *sql.DB) error {
	for _, q := range []string{
		`SELECT ` + machineColumns + ` FROM machines LIMIT 0`,
		`SELECT ` + eventColumns + ` FROM events LIMIT 0`,
	} {
		rows, err := db.Query(q)
		if err != nil {
			return err
		}
		rows.Close()
	}
	return nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) Record(ctx context.Context, e Event) error {
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO events (at, kind, work, machine, provider, type, config, detail) VALUES (?, ?, ?, ?, ?, ?, ?, ?)`,
		formatTime(e.At), e.Kind, e.Work, e.Machine, e.Provider, e.Type, e.Config, e.Detail)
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
	rows, err := s.db.QueryContext(ctx, `SELECT `+eventColumns+` FROM events `+where, args...)
	if err != nil {
		return nil, fmt.Errorf("reading events: %w", err)
	}
	defer rows.Close()
	events := []Event{}
	for rows.Next() {
		var e Event
		var at string
		if err := rows.Scan(&at, &e.Kind, &e.Work, &e.Machine, &e.Provider, &e.Type, &e.Config, &e.Detail); err != nil {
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
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM machines WHERE state NOT IN ('retired', 'abandoned')`).Scan(&n); err != nil {
		return 0, fmt.Errorf("counting machines: %w", err)
	}
	return n, nil
}

type Machine struct {
	Name       string
	Provider   string
	Type       string
	ProviderID string
	// Config is the key of the machine config the machine launched with.
	// It serves only work with the same key.
	Config    string
	State     string
	CreatedAt time.Time
	UpdatedAt time.Time
	// BusyAt is when the machine last ran work, as far as Trireme saw.
	// Zero means it has run none.
	BusyAt time.Time
	// FailedAt is when the machine first failed since it was last ready.
	// Zero means it has not failed.
	FailedAt time.Time
}

// IdleSince is when a ready machine last ran work or became ready.
func (m Machine) IdleSince() time.Time {
	if m.BusyAt.After(m.UpdatedAt) {
		return m.BusyAt
	}
	return m.UpdatedAt
}

// AddMachine records a machine about to launch. It takes the name of a
// retired machine, whose launch and retirement stay in the event log.
func (s *Store) AddMachine(ctx context.Context, m Machine) error {
	res, err := s.db.ExecContext(ctx,
		`INSERT INTO machines (name, provider, type, provider_id, config, state, created_at, updated_at)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT (name) DO UPDATE SET provider = excluded.provider, type = excluded.type,
		   provider_id = excluded.provider_id, config = excluded.config, state = excluded.state, busy_at = '', failed_at = '',
		   created_at = excluded.created_at, updated_at = excluded.updated_at
		 WHERE machines.state = 'retired'`,
		m.Name, m.Provider, m.Type, m.ProviderID, m.Config, m.State, formatTime(m.CreatedAt), formatTime(m.UpdatedAt))
	if err != nil {
		return fmt.Errorf("recording machine %s: %w", m.Name, err)
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return fmt.Errorf("recording machine %s: a machine of that name is still in the pool", m.Name)
	}
	return nil
}

// SetMachine moves a machine to state. An empty providerID keeps the one
// on record. The first move to failed sets FailedAt, and only a move to
// ready clears it, so steps between failures keep the first failure time.
func (s *Store) SetMachine(ctx context.Context, name, state, providerID string, at time.Time) error {
	_, err := s.db.ExecContext(ctx,
		`UPDATE machines SET state = ?1, provider_id = CASE WHEN ?2 = '' THEN provider_id ELSE ?2 END, updated_at = ?3,
		   failed_at = CASE WHEN ?1 = 'ready' THEN '' WHEN ?1 = 'failed' AND failed_at = '' THEN ?3 ELSE failed_at END
		 WHERE name = ?4`,
		state, providerID, formatTime(at), name)
	if err != nil {
		return fmt.Errorf("updating machine %s: %w", name, err)
	}
	return nil
}

func (s *Store) SetBusy(ctx context.Context, name string, at time.Time) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE machines SET busy_at = ? WHERE name = ?`, formatTime(at), name); err != nil {
		return fmt.Errorf("updating machine %s: %w", name, err)
	}
	return nil
}

// Machines lists the machines that are not retired, oldest first.
func (s *Store) Machines(ctx context.Context) ([]Machine, error) {
	return s.machines(ctx, `WHERE state != 'retired' ORDER BY created_at, name`)
}

func (s *Store) MachineNamed(ctx context.Context, name string) (Machine, bool, error) {
	ms, err := s.machines(ctx, `WHERE name = ?`, name)
	if err != nil || len(ms) == 0 {
		return Machine{}, false, err
	}
	return ms[0], true, nil
}

func (s *Store) machines(ctx context.Context, where string, args ...any) ([]Machine, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+machineColumns+` FROM machines `+where, args...)
	if err != nil {
		return nil, fmt.Errorf("reading machines: %w", err)
	}
	defer rows.Close()
	machines := []Machine{}
	for rows.Next() {
		var m Machine
		var created, updated, busy, failed string
		if err := rows.Scan(&m.Name, &m.Provider, &m.Type, &m.ProviderID, &m.Config, &m.State, &created, &updated, &busy, &failed); err != nil {
			return nil, fmt.Errorf("reading machines: %w", err)
		}
		if m.CreatedAt, err = parseTime(created); err != nil {
			return nil, fmt.Errorf("reading machines: %w", err)
		}
		if m.UpdatedAt, err = parseTime(updated); err != nil {
			return nil, fmt.Errorf("reading machines: %w", err)
		}
		if busy != "" {
			if m.BusyAt, err = parseTime(busy); err != nil {
				return nil, fmt.Errorf("reading machines: %w", err)
			}
		}
		if failed != "" {
			if m.FailedAt, err = parseTime(failed); err != nil {
				return nil, fmt.Errorf("reading machines: %w", err)
			}
		}
		machines = append(machines, m)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("reading machines: %w", err)
	}
	return machines, nil
}

// CountEvents counts the events of a kind, for example to number launches.
func (s *Store) CountEvents(ctx context.Context, kind string) (int, error) {
	var n int
	if err := s.db.QueryRowContext(ctx, `SELECT count(*) FROM events WHERE kind = ?`, kind).Scan(&n); err != nil {
		return 0, fmt.Errorf("counting %s events: %w", kind, err)
	}
	return n, nil
}

// Streak counts how many events of kind came last for a provider, type and
// machine config since the last event of kind reset, and when the newest of
// them was.
func (s *Store) Streak(ctx context.Context, provider, typ, config, kind, reset string) (int, time.Time, error) {
	var n int
	var at string
	err := s.db.QueryRowContext(ctx, `
		WITH streak AS (
		  SELECT id, at FROM events
		  WHERE provider = ?1 AND type = ?2 AND config = ?3 AND kind = ?4
		    AND id > coalesce((SELECT max(id) FROM events WHERE provider = ?1 AND type = ?2 AND config = ?3 AND kind = ?5), 0)
		)
		SELECT count(*), coalesce((SELECT at FROM streak ORDER BY id DESC LIMIT 1), '') FROM streak`,
		provider, typ, config, kind, reset).Scan(&n, &at)
	if err != nil {
		return 0, time.Time{}, fmt.Errorf("reading the %s streak: %w", kind, err)
	}
	if n == 0 {
		return 0, time.Time{}, nil
	}
	last, err := parseTime(at)
	if err != nil {
		return 0, time.Time{}, fmt.Errorf("reading the %s streak: %w", kind, err)
	}
	return n, last, nil
}

// maxLogBytes keeps a chatty provisioning script from filling the database.
// The end of the output says most about a failure, so that is what stays.
const maxLogBytes = 1 << 20

type ProvisionLog struct {
	Machine   string
	StartedAt time.Time
	EndedAt   time.Time
	// Error is why provisioning failed. Empty means it succeeded.
	Error  string
	Output []byte
}

func (s *Store) SaveProvisionLog(ctx context.Context, l ProvisionLog) error {
	out := l.Output
	if len(out) > maxLogBytes {
		out = append([]byte("[earlier output cut]\n"), out[len(out)-maxLogBytes:]...)
	}
	if out == nil {
		out = []byte{}
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO provision_logs (machine, started_at, ended_at, error, output) VALUES (?, ?, ?, ?, ?)`,
		l.Machine, formatTime(l.StartedAt), formatTime(l.EndedAt), l.Error, out)
	if err != nil {
		return fmt.Errorf("saving the provisioning log of %s: %w", l.Machine, err)
	}
	return nil
}

// LastProvisionLog gives the newest provisioning log of a machine name.
func (s *Store) LastProvisionLog(ctx context.Context, machine string) (ProvisionLog, bool, error) {
	l := ProvisionLog{Machine: machine}
	var started, ended string
	err := s.db.QueryRowContext(ctx,
		`SELECT started_at, ended_at, error, output FROM provision_logs WHERE machine = ? ORDER BY id DESC LIMIT 1`, machine).
		Scan(&started, &ended, &l.Error, &l.Output)
	if errors.Is(err, sql.ErrNoRows) {
		return ProvisionLog{}, false, nil
	}
	if err != nil {
		return ProvisionLog{}, false, fmt.Errorf("reading the provisioning log of %s: %w", machine, err)
	}
	if l.StartedAt, err = parseTime(started); err != nil {
		return ProvisionLog{}, false, fmt.Errorf("reading the provisioning log of %s: %w", machine, err)
	}
	if l.EndedAt, err = parseTime(ended); err != nil {
		return ProvisionLog{}, false, fmt.Errorf("reading the provisioning log of %s: %w", machine, err)
	}
	return l, true, nil
}

func formatTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

func parseTime(s string) (time.Time, error) {
	return time.Parse(time.RFC3339Nano, s)
}
