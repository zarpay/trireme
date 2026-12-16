package takt_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/zarpay/trireme/internal/jobsystem"
	"github.com/zarpay/trireme/internal/jobsystem/takt"
)

// recorded answers takt commands with output recorded from a real
// coordinator, in testdata.
func recorded(t *testing.T, files map[string]string) takt.Runner {
	t.Helper()
	return func(_ context.Context, args ...string) ([]byte, error) {
		name, ok := files[strings.Join(args, " ")]
		if !ok {
			return nil, errors.New("unexpected takt " + strings.Join(args, " "))
		}
		if strings.HasPrefix(name, "{") {
			return []byte(name), nil
		}
		return os.ReadFile(filepath.Join("testdata", name))
	}
}

func open(t *testing.T, status string) *takt.Adapter {
	t.Helper()
	a, err := takt.New(context.Background(), recorded(t, map[string]string{
		"version --json": "version.json",
		"status --json":  status,
	}))
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestNew_AcceptsTestedVersions(t *testing.T) {
	a := open(t, "status.json")
	if a.Version != "0.1.6" || a.CoordinatorVersion != "0.1.2" {
		t.Errorf("versions = %s, coordinator %s", a.Version, a.CoordinatorVersion)
	}
}

func TestNew_RefusesUntestedVersions(t *testing.T) {
	tests := []struct {
		name    string
		version string
		want    string
	}{
		{"takt", `{"version":"0.2.0","coordinator":{"version":"0.1.2"}}`, "takt 0.2.0 is not supported: Trireme is tested with takt 0.1.6"},
		{"coordinator", `{"version":"0.1.6","coordinator":{"version":"0.1.1"}}`, "the Takt coordinator runs 0.1.1, which is not supported: Trireme is tested with coordinators on 0.1.2"},
		{"no coordinator", `{"version":"0.1.6"}`, "reached no coordinator"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := takt.New(context.Background(), recorded(t, map[string]string{"version --json": tt.version}))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error = %v, want it to say %q", err, tt.want)
			}
		})
	}
}

func TestWork_LeavesOutHereJobs(t *testing.T) {
	work, err := open(t, "status.json").Work(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []jobsystem.Work{
		{
			ID:           "20261216-181248-4c82c8a2",
			Requirements: jobsystem.Requirements{Cores: 0, MemoryMB: 14336, Traits: []string{}},
			Source:       "/home/user/Source/zar/core",
			WaitingSince: mustTime(t, "2026-12-16T18:12:48.091195581+01:00"),
			Reason:       "waits for rocinante: 13 GB of 31 GB memory unreserved, 4 GB more kept for interactive use, needs 16 GB",
		},
		{
			ID:           "20261216-181252-ca7c0358",
			Requirements: jobsystem.Requirements{Cores: 0, MemoryMB: 26624, Traits: []string{}},
			Source:       "/home/user/Source/zar/core",
			WaitingSince: mustTime(t, "2026-12-16T18:12:52.41721702+01:00"),
			Reason:       "28672MB asked is more than any eligible machine can give, so it runs with 27136MB, the most rocinante can (memory cap too); waits for rocinante: 13 GB of 31 GB memory unreserved, 4 GB more kept for interactive use, needs 26 GB",
		},
	}
	if !reflect.DeepEqual(work, want) {
		t.Errorf("work =\n%+v\nwant\n%+v", work, want)
	}
}

func TestWork_NoneWaiting(t *testing.T) {
	work, err := open(t, "status-idle.json").Work(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(work) != 0 {
		t.Errorf("work = %+v, want none", work)
	}
}

// One machine ran the recording, so Takt left out wait_room there: it says
// it only when several machines could run a job.
func TestWork_WaitsForRoomWhenTaktSaysSo(t *testing.T) {
	status := `{"queued": [
		{"id": "room", "needs": {"cores": 2, "mem_mb": 4096}, "wait_reason": "a: 0 of 8 cores free · b: 0 of 4 cores free", "wait_room": "a: 0 of 8 cores free · b: 0 of 4 cores free"},
		{"id": "other", "container": {}, "needs": {"cores": 2, "mem_mb": 4096, "features": ["cuda", "browser"]}, "wait_reason": "needs cuda"}
	]}`
	work, err := open(t, status).Work(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(work) != 2 || !work[0].WaitsForRoom || work[1].WaitsForRoom {
		t.Fatalf("work = %+v", work)
	}
	if got := work[1].Requirements.Traits; !reflect.DeepEqual(got, []string{"cuda"}) {
		t.Errorf("traits of a container job = %v, want its image to bring the browser", got)
	}
}

func mustTime(t *testing.T, s string) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t.Fatal(err)
	}
	return at
}

func TestEnlist_RunsTheJoinLineWithTheName(t *testing.T) {
	a, err := takt.New(context.Background(), recorded(t, map[string]string{
		"version --json":                "version.json",
		"join-command --host 127.0.0.1": "join-command.txt",
		"status --json":                 `{"machines": [{"name": "trireme-hans-r1", "state": "ready", "online": true}]}`,
	}))
	if err != nil {
		t.Fatal(err)
	}
	var ran []string
	err = a.Enlist(context.Background(), "trireme-hans-r1", func(_ context.Context, script string) ([]byte, error) {
		ran = append(ran, script)
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	want := `sh -c "$(curl -fsSk https://127.0.0.1:7743/install)" takt-install --token tkj_secret --name trireme-hans-r1`
	if len(ran) != 1 || ran[0] != want {
		t.Errorf("ran %q, want %q", ran, want)
	}
}

func TestEnlist_HidesTheTokenWhenTheJoinFails(t *testing.T) {
	a, err := takt.New(context.Background(), recorded(t, map[string]string{
		"version --json":                "version.json",
		"join-command --host 127.0.0.1": "join-command.txt",
	}))
	if err != nil {
		t.Fatal(err)
	}
	err = a.Enlist(context.Background(), "trireme-hans-r1", func(context.Context, string) ([]byte, error) {
		return []byte("+ takt-install --token tkj_secret\ncurl: (7) connection refused"), errors.New("exit status 1")
	})
	if err == nil || strings.Contains(err.Error(), "tkj_secret") || !strings.Contains(err.Error(), "connection refused") {
		t.Errorf("error = %v", err)
	}
}

func TestValidName(t *testing.T) {
	for name, ok := range map[string]bool{
		"trireme-hans-r1": true, "a": true, "local": false, "Trireme": false, "-a": false,
		"a_b": false, strings.Repeat("a", 63): true, strings.Repeat("a", 64): false,
	} {
		if err := takt.ValidName(name); (err == nil) != ok {
			t.Errorf("ValidName(%q) = %v, want ok %v", name, err, ok)
		}
	}
}

func TestWorkers_ReadsWhenEachLastRanWorkAndWentOffline(t *testing.T) {
	recent, err := open(t, "status-recent.json").Workers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(recent) != 1 || recent[0].Name != "rocinante" || recent[0].RunningJobs != 1 || !recent[0].OfflineSince.IsZero() {
		t.Fatalf("workers = %+v", recent)
	}
	if want := mustTime(t, "2026-12-16T19:42:13.002361692+01:00"); !recent[0].LastJobEnded.Equal(want) {
		t.Errorf("last job ended = %s, want %s", recent[0].LastJobEnded, want)
	}

	all, err := open(t, "status.json").Workers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range all {
		if w.Name == "takt-2" && !w.OfflineSince.Equal(mustTime(t, "2026-12-15T14:13:51.509452729+01:00")) {
			t.Errorf("takt-2 offline since %s", w.OfflineSince)
		}
	}
}

func TestDrain_SaysHowManyJobsWentBackToTheQueue(t *testing.T) {
	tests := []struct {
		name    string
		output  string
		want    int
		wantErr bool
	}{
		{"nothing ran", "jobs-off-idle.txt", 0, false},
		{"jobs ran", "jobs-off-busy.txt", 2, false},
		{"unknown words", "{ unexpected }", 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a, err := takt.New(context.Background(), recorded(t, map[string]string{
				"version --json":                         "version.json",
				"machine set trireme-hans-r1 --jobs off": tt.output,
			}))
			if err != nil {
				t.Fatal(err)
			}
			got, err := a.Drain(context.Background(), "trireme-hans-r1")
			if (err != nil) != tt.wantErr || got != tt.want {
				t.Errorf("Drain = %d, %v; want %d, error %v", got, err, tt.want, tt.wantErr)
			}
		})
	}
}
