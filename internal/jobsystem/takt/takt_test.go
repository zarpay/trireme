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
