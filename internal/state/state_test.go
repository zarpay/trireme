package state_test

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zarpay/trireme/internal/state"
)

func TestOpen_RefusesADatabaseFromAnUnreleasedBuild(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trireme.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE machines (name TEXT PRIMARY KEY, provider TEXT NOT NULL, type TEXT NOT NULL,
		provider_id TEXT NOT NULL DEFAULT '', config TEXT NOT NULL DEFAULT '', state TEXT NOT NULL,
		created_at TEXT NOT NULL, updated_at TEXT NOT NULL, busy_at TEXT NOT NULL DEFAULT '');
		INSERT INTO machines (name, provider, type, state, created_at, updated_at)
		VALUES ('trireme-hans-r1', 'boat', 'small', 'failed', '2026-12-16T18:00:00Z', '2026-12-16T18:00:00Z');
		PRAGMA user_version = 4;`); err != nil {
		t.Fatal(err)
	}
	db.Close()

	_, err = state.Open(path)
	if err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "delete it") {
		t.Errorf("err = %v, want a refusal that names %s", err, path)
	}
}
