package cli_test

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/zarpay/trireme/internal/cli"
	"github.com/zarpay/trireme/internal/config"
	"github.com/zarpay/trireme/internal/jobsystem/takt"
	"github.com/zarpay/trireme/internal/state"
)

const taktStatus = `{
  "queued": [{"id": "job-1", "work_dir": "/src/core", "created_at": "2026-12-16T11:59:00Z", "needs": {"cores": 2, "mem_mb": 5120},
              "wait_reason": "waits for rocinante: 0 of 12 cores free, needs 2"}]
}`

func fakeTakt(version string) func(context.Context, ...string) ([]byte, error) {
	return func(_ context.Context, args ...string) ([]byte, error) {
		switch strings.Join(args, " ") {
		case "version --json":
			return []byte(`{"version": "` + version + `", "coordinator": {"version": "0.2.0"}}`), nil
		case "status --json":
			return []byte(taktStatus), nil
		}
		return nil, errors.New("unexpected takt call")
	}
}

func (e *env) runWith(t *testing.T, ctx context.Context, version string, args ...string) (string, error) {
	t.Helper()
	return e.runTo(t, ctx, &bytes.Buffer{}, fakeTakt(version), args...)
}

func (e *env) runTo(t *testing.T, ctx context.Context, out output, runTakt takt.Runner, args ...string) (string, error) {
	t.Helper()
	cmd := cli.New(e.client, func() time.Time { return noon }, runTakt)
	cmd.SetOut(out)
	cmd.SetErr(out)
	cmd.SetArgs(args)
	err := cmd.ExecuteContext(ctx)
	return out.String(), err
}

type output interface {
	io.Writer
	String() string
}

// stopAfterPass ends serve once it has printed text, by default its first
// decision.
type stopAfterPass struct {
	bytes.Buffer
	cancel context.CancelFunc
	text   string
}

func (s *stopAfterPass) Write(p []byte) (int, error) {
	n, err := s.Buffer.Write(p)
	if strings.Contains(s.String(), cmp.Or(s.text, "would launch")) {
		s.cancel()
	}
	return n, err
}

func setupServe(t *testing.T) *env {
	t.Helper()
	e := setup(t, "[providers.boat]\n")
	e.signIn(t)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	return e
}

func TestMachines_ListsThePool(t *testing.T) {
	e := setupServe(t)
	out, err := e.runWith(t, context.Background(), "0.2.0", "machines")
	if err != nil || !strings.Contains(out, "has not run yet") {
		t.Fatalf("machines before serve = %q, %v", out, err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if out, err := e.runTo(t, ctx, &stopAfterPass{cancel: cancel}, fakeTakt("0.2.0"), "serve", "--dry-run", "--every", "1h"); err != nil {
		t.Fatalf("serve: %v\n%s", err, out)
	}
	out, err = e.runWith(t, context.Background(), "0.2.0", "machines")
	if err != nil || !strings.Contains(out, "The pool has no machines.") {
		t.Errorf("machines after a dry run = %q, %v", out, err)
	}
}

func TestServe_KeepsMachinesAliveUntilTaktCanBeUsed(t *testing.T) {
	e := setupServe(t)
	store, err := state.Open(config.StatePath("trireme.db"))
	if err != nil {
		t.Fatal(err)
	}
	err = store.AddMachine(context.Background(), state.Machine{Name: "trireme-you-left", Provider: "boat", Type: "small", ProviderID: "bx_left", State: state.MachineReady, CreatedAt: noon, UpdatedAt: noon})
	store.Close()
	if err != nil {
		t.Fatal(err)
	}

	// Takt becomes usable on the third look, so serve waits two rounds.
	looks, keptWhileWaiting := 0, false
	runTakt := func(ctx context.Context, args ...string) ([]byte, error) {
		version := "9.9.9"
		if strings.Join(args, " ") == "version --json" {
			if looks++; looks >= 3 {
				version = "0.2.0"
			}
			if looks == 3 {
				keptWhileWaiting = e.boat.saw(http.MethodPatch, "/api/v1/sandboxes/bx_left")
			}
		}
		return fakeTakt(version)(ctx, args...)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	out := &stopAfterPass{cancel: cancel, text: "Trireme: launching machines"}
	if _, err := e.runTo(t, ctx, out, runTakt, "serve", "--every", "10ms"); err != nil {
		t.Fatalf("serve: %v\n%s", err, out)
	}
	if !strings.Contains(out.String(), "tested with takt 0.1.6, 0.2.0") || !strings.Contains(out.String(), "Trireme: launching machines") {
		t.Errorf("serve did not say why it waits, or did not start once Takt could be used:\n%s", out)
	}
	if !keptWhileWaiting {
		t.Errorf("no keep-alive for bx_left while Takt could not be used")
	}
}

func TestServe_RefusesASecondServeOnTheSameRecords(t *testing.T) {
	e := setupServe(t)
	unlock, err := state.Lock(config.StatePath("trireme.lock"))
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	for _, args := range [][]string{{"serve", "--dry-run"}, {"serve"}} {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		_, err := e.runWith(t, ctx, "0.2.0", args...)
		cancel()
		if err == nil || !strings.Contains(err.Error(), "another trireme serve") {
			t.Errorf("%v: error = %v, want it refused", args, err)
		}
	}
}

func TestStatus_ShowsWhatServeDecided(t *testing.T) {
	e := setupServe(t)
	out, err := e.runWith(t, context.Background(), "0.2.0", "status")
	if err != nil || !strings.Contains(out, "has not run yet") {
		t.Fatalf("status before serve = %q, %v", out, err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	served := &stopAfterPass{cancel: cancel}
	out, err = e.runTo(t, ctx, served, fakeTakt("0.2.0"), "serve", "--dry-run", "--every", "1h")
	if err != nil {
		t.Fatalf("serve: %v\n%s", err, out)
	}
	if !strings.Contains(out, "would launch boat default for job-1") {
		t.Errorf("serve printed %q", out)
	}

	out, err = e.runWith(t, context.Background(), "0.2.0", "status")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"job-1", "would launch boat default", "job system: waits for rocinante: 0 of 12 cores free", "started: dry run against takt 0.2.0"} {
		if !strings.Contains(out, want) {
			t.Errorf("status lacks %q:\n%s", want, out)
		}
	}
}

func TestStatus_ListsTheMachinesTriremeGaveUp(t *testing.T) {
	e := setupServe(t)
	store, err := state.Open(config.StatePath("trireme.db"))
	if err != nil {
		t.Fatal(err)
	}
	err = store.AddMachine(context.Background(), state.Machine{Name: "trireme-you-x3k", Provider: "boat", Type: "small", ProviderID: "bx_x3k", State: state.MachineAbandoned, CreatedAt: noon, UpdatedAt: noon})
	store.Close()
	if err != nil {
		t.Fatal(err)
	}

	out, err := e.runWith(t, context.Background(), "0.2.0", "status")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"delete it by hand", "trireme-you-x3k", "bx_x3k"} {
		if !strings.Contains(out, want) {
			t.Errorf("status lacks %q:\n%s", want, out)
		}
	}
}

func TestLogs_PrintsAMachinesProvisioningOutput(t *testing.T) {
	e := setupServe(t)
	if _, err := e.runWith(t, context.Background(), "0.2.0", "logs", "trireme-you-x3k"); err == nil || !strings.Contains(err.Error(), "has not run yet") {
		t.Fatalf("logs before serve: %v", err)
	}

	store, err := state.Open(config.StatePath("trireme.db"))
	if err != nil {
		t.Fatal(err)
	}
	err = store.SaveProvisionLog(context.Background(), state.ProvisionLog{
		Machine: "trireme-you-x3k", StartedAt: noon, EndedAt: noon.Add(12 * time.Second),
		Error: "exit status 1", Output: []byte("cloning the mirror\nno space left\n"),
	})
	store.Close()
	if err != nil {
		t.Fatal(err)
	}

	out, err := e.runWith(t, context.Background(), "0.2.0", "logs", "trireme-you-x3k")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"took 12s and failed: exit status 1", "cloning the mirror\nno space left\n"} {
		if !strings.Contains(out, want) {
			t.Errorf("logs lacks %q:\n%s", want, out)
		}
	}
	if _, err := e.runWith(t, context.Background(), "0.2.0", "logs", "trireme-you-other"); err == nil || !strings.Contains(err.Error(), "has no provisioning log") {
		t.Errorf("logs of an unknown machine: %v", err)
	}
}
