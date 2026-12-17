package cli_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/zarpay/trireme/internal/config"
	"github.com/zarpay/trireme/internal/state"
)

const taktStatus = `{
  "queued": [{"id": "job-1", "work_dir": "/src/core", "created_at": "2026-12-16T11:59:00Z", "needs": {"cores": 2, "mem_mb": 5120},
              "wait_reason": "waits for rocinante: 0 of 12 cores free, needs 2"}]
}`

func fakeTakt(_ context.Context, args ...string) ([]byte, error) {
	if strings.Join(args, " ") == "status --json" {
		return []byte(taktStatus), nil
	}
	return nil, errors.New("unexpected takt call")
}

func setupServe(t *testing.T) *env {
	t.Helper()
	e := setup(t, "[providers.boat]\n")
	e.signIn(t)
	return e
}

func dryRun(t *testing.T, e *env) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	calls := 0
	stopAtSecondPass := func(ctx context.Context, args ...string) ([]byte, error) {
		if calls++; calls == 2 {
			cancel()
		}
		return fakeTakt(ctx, args...)
	}
	var out bytes.Buffer
	if err := e.exec(ctx, &out, stopAtSecondPass, "serve", "--dry-run", "--every", "10ms"); err != nil {
		t.Fatalf("serve: %v\n%s", err, &out)
	}
}

func statePath(t *testing.T, name string) string {
	t.Helper()
	path, err := config.StatePath(name)
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func openStore(t *testing.T) *state.Store {
	t.Helper()
	store, err := state.Open(statePath(t, "trireme.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func TestServe(t *testing.T) {
	for _, args := range [][]string{{"serve", "--dry-run"}, {"serve"}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			e := setupServe(t)
			unlock, err := state.Lock(statePath(t, "trireme.lock"))
			if err != nil {
				t.Fatal(err)
			}
			defer unlock()

			if _, err := e.run(args...); err == nil || !strings.Contains(err.Error(), "another trireme serve") {
				t.Errorf("serve error = %v, want it refused", err)
			}
		})
	}
}

func TestStatus(t *testing.T) {
	tests := []struct {
		name    string
		prepare func(*testing.T, *env)
		want    []string
	}{
		{name: "not run", want: []string{"has not run yet"}},
		{
			name:    "dry run",
			prepare: dryRun,
			want:    []string{"job-1", "would launch boat default for job-1", "job system: waits for rocinante: 0 of 12 cores free", "started: dry run"},
		},
		{
			name: "abandoned machine",
			prepare: func(t *testing.T, _ *env) {
				m := state.Machine{Name: "trireme-you-x3k", Provider: "boat", Type: "small", ProviderID: "bx_x3k", State: state.MachineAbandoned, CreatedAt: noon, UpdatedAt: noon}
				if err := openStore(t).AddMachine(context.Background(), m); err != nil {
					t.Fatal(err)
				}
			},
			want: []string{"delete it by hand", "trireme-you-x3k", "bx_x3k"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := setupServe(t)
			if tt.prepare != nil {
				tt.prepare(t, e)
			}

			out, err := e.run("status")

			if err != nil {
				t.Fatal(err)
			}
			for _, want := range tt.want {
				if !strings.Contains(out, want) {
					t.Errorf("status lacks %q:\n%s", want, out)
				}
			}
		})
	}
}

func TestMachines(t *testing.T) {
	tests := []struct {
		name    string
		prepare func(*testing.T, *env)
		want    string
	}{
		{name: "not run", want: "has not run yet"},
		{name: "empty pool", prepare: dryRun, want: "The pool has no machines."},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := setupServe(t)
			if tt.prepare != nil {
				tt.prepare(t, e)
			}

			out, err := e.run("machines")

			if err != nil || !strings.Contains(out, tt.want) {
				t.Errorf("machines = %q, %v; want %q", out, err, tt.want)
			}
		})
	}
}

func TestLogs(t *testing.T) {
	tests := []struct {
		name    string
		saved   bool
		machine string
		want    []string
		wantErr string
	}{
		{name: "not run", machine: "trireme-you-x3k", wantErr: "has not run yet"},
		{name: "failed provisioning", saved: true, machine: "trireme-you-x3k", want: []string{"took 12s and failed: exit status 1", "cloning the mirror\nno space left\n"}},
		{name: "no log", saved: true, machine: "trireme-you-other", wantErr: "has no provisioning log"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := setupServe(t)
			if tt.saved {
				err := openStore(t).SaveProvisionLog(context.Background(), state.ProvisionLog{
					Machine:   "trireme-you-x3k",
					StartedAt: noon,
					EndedAt:   noon.Add(12 * time.Second),
					Error:     "exit status 1",
					Output:    []byte("cloning the mirror\nno space left\n"),
				})
				if err != nil {
					t.Fatal(err)
				}
			}

			out, err := e.run("logs", tt.machine)

			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("logs error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			for _, want := range tt.want {
				if !strings.Contains(out, want) {
					t.Errorf("logs lacks %q:\n%s", want, out)
				}
			}
		})
	}
}
