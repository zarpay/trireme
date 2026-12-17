package takt_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zarpay/trireme/internal/jobsystem"
	"github.com/zarpay/trireme/internal/jobsystem/takt"
)

// recordings are the Takt releases whose output testdata holds, one folder
// each, recorded from a real coordinator. A version is tested when it has
// a recording here.
var recordings = []string{"0.1.6", "0.2.0"}

// recorded answers takt commands with output recorded in testdata/release.
func recorded(t *testing.T, release string, files map[string]string) takt.Runner {
	t.Helper()
	return func(_ context.Context, args ...string) ([]byte, error) {
		name, ok := files[strings.Join(args, " ")]
		if !ok {
			return nil, errors.New("unexpected takt " + strings.Join(args, " "))
		}
		if strings.HasPrefix(name, "{") {
			return []byte(name), nil
		}
		return os.ReadFile(filepath.Join("testdata", release, name))
	}
}

func open(t *testing.T, release, status string) *takt.Adapter {
	t.Helper()
	a, err := takt.New(context.Background(), recorded(t, release, map[string]string{
		"version --json": "version.json",
		"status --json":  status,
	}))
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestTestedVersionsAreTheRecordedOnes(t *testing.T) {
	versions, coordinators := []string{}, []string{}
	for _, release := range recordings {
		a := open(t, release, "status.json")
		if !slices.Contains(versions, a.Version) {
			versions = append(versions, a.Version)
		}
		if !slices.Contains(coordinators, a.CoordinatorVersion) {
			coordinators = append(coordinators, a.CoordinatorVersion)
		}
	}
	if !reflect.DeepEqual(versions, takt.TestedVersions) {
		t.Errorf("recorded takt %v, tested list %v", versions, takt.TestedVersions)
	}
	if !reflect.DeepEqual(coordinators, takt.TestedCoordinatorVersions) {
		t.Errorf("recorded coordinators %v, tested list %v", coordinators, takt.TestedCoordinatorVersions)
	}
}

func TestNew_RefusesUntestedVersions(t *testing.T) {
	tests := []struct {
		name    string
		version string
		want    string
	}{
		{"takt", `{"version":"0.3.0","coordinator":{"version":"0.2.0"}}`, "takt 0.3.0 is not supported: Trireme is tested with takt 0.1.6, 0.2.0"},
		{"coordinator", `{"version":"0.2.0","coordinator":{"version":"0.1.1"}}`, "the Takt coordinator runs 0.1.1, which is not supported: Trireme is tested with coordinators on 0.1.2, 0.2.0"},
		{"no coordinator", `{"version":"0.2.0"}`, "reached no coordinator"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := takt.New(context.Background(), recorded(t, "", map[string]string{"version --json": tt.version}))
			if err == nil || !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error = %v, want it to say %q", err, tt.want)
			}
		})
	}
}

func TestCheck_RefusesAVersionThatChangedAfterNew(t *testing.T) {
	version := `{"version":"0.2.0","coordinator":{"version":"0.2.0"}}`
	a, err := takt.New(context.Background(), func(context.Context, ...string) ([]byte, error) { return []byte(version), nil })
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Check(context.Background()); err != nil {
		t.Fatalf("Check = %v on the same version", err)
	}
	version = `{"version":"0.3.0","coordinator":{"version":"0.2.0"}}`
	if err := a.Check(context.Background()); err == nil || !strings.Contains(err.Error(), "takt 0.3.0 is not supported") {
		t.Errorf("Check = %v after an upgrade to 0.3.0", err)
	}
}

func TestWork_LeavesOutHereJobs(t *testing.T) {
	work, err := open(t, "0.1.6", "status.json").Work(context.Background())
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

func TestWork_ReadsWorkThatWaitsForMeasuredMemory(t *testing.T) {
	work, err := open(t, "0.2.0", "status.json").Work(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := []jobsystem.Work{{
		ID:           "20261217-090840-5a600d36",
		Requirements: jobsystem.Requirements{Cores: 0, MemoryMB: 12288, Traits: []string{}},
		Source:       "/home/user/Source/zar/core",
		WaitingSince: mustTime(t, "2026-12-17T09:08:40.212129554+01:00"),
		Reason:       "waits for rocinante: 8.9 GB of 8.9 GB of the memory for jobs free, needs 14 GB",
	}}
	if !reflect.DeepEqual(work, want) {
		t.Errorf("work =\n%+v\nwant\n%+v", work, want)
	}
}

func TestWork_NoneWaiting(t *testing.T) {
	for _, tt := range []struct{ release, status string }{{"0.1.6", "status-idle.json"}, {"0.2.0", "status-busy.json"}} {
		t.Run(tt.release, func(t *testing.T) {
			work, err := open(t, tt.release, tt.status).Work(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if len(work) != 0 {
				t.Errorf("work = %+v, want none", work)
			}
		})
	}
}

// One machine ran the recording, so Takt left out wait_room there: it says
// it only when several machines could run a job.
func TestWork_WaitsForRoomWhenTaktSaysSo(t *testing.T) {
	status := `{"queued": [
		{"id": "room", "needs": {"cores": 2, "mem_mb": 4096}, "wait_reason": "a: 0 of 8 cores free · b: 0 of 4 cores free", "wait_room": "a: 0 of 8 cores free · b: 0 of 4 cores free"},
		{"id": "other", "container": {}, "needs": {"cores": 2, "mem_mb": 4096, "features": ["cuda", "browser"]}, "wait_reason": "needs cuda"}
	]}`
	work, err := open(t, "0.2.0", status).Work(context.Background())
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
	for _, release := range recordings {
		t.Run(release, func(t *testing.T) {
			a, err := takt.New(context.Background(), recorded(t, release, map[string]string{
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
			if len(ran) != 1 || !strings.HasPrefix(ran[0], `sh -c "$(curl -fsSk `) || !strings.HasSuffix(ran[0], " takt-install --token tkj_secret --name trireme-hans-r1") {
				t.Errorf("ran %q, want the join line with the name at its end", ran)
			}
		})
	}
}

func TestEnlist_HidesTheTokenWhenTheJoinFails(t *testing.T) {
	a, err := takt.New(context.Background(), recorded(t, "0.2.0", map[string]string{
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

func TestCheckName(t *testing.T) {
	a := &takt.Adapter{}
	for name, ok := range map[string]bool{
		"trireme-hans-r1": true, "a": true, "local": false, "Trireme": false, "-a": false,
		"a_b": false, strings.Repeat("a", 63): true, strings.Repeat("a", 64): false,
	} {
		if err := a.CheckName(name); (err == nil) != ok {
			t.Errorf("CheckName(%q) = %v, want ok %v", name, err, ok)
		}
	}
}

func TestAdmits_KeepsRoomForTheWorkerAndTaktsHeadroom(t *testing.T) {
	tests := []struct {
		name     string
		r        jobsystem.Requirements
		memoryMB int
		vcpu     int
		want     bool
	}{
		{"the most a 3.8 GB machine takes", jobsystem.Requirements{Cores: 2, MemoryMB: 2099}, 3891, 2, true},
		{"1 MB more than that", jobsystem.Requirements{Cores: 2, MemoryMB: 2100}, 3891, 2, false},
		{"a 15.2 GB machine keeps 5% headroom", jobsystem.Requirements{Cores: 1, MemoryMB: 13506}, 15564, 8, true},
		{"a 60.8 GB machine keeps at most 2 GB", jobsystem.Requirements{Cores: 1, MemoryMB: 58931}, 62259, 32, true},
		{"more cores than the machine has", jobsystem.Requirements{Cores: 4, MemoryMB: 512}, 7782, 2, false},
	}
	a := &takt.Adapter{}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := a.Admits(tt.r, tt.memoryMB, tt.vcpu); got != tt.want {
				t.Errorf("Admits(%+v, %d, %d) = %v, want %v", tt.r, tt.memoryMB, tt.vcpu, got, tt.want)
			}
		})
	}
}

func TestWorkers_ReadsWhenEachLastRanWorkAndWentOffline(t *testing.T) {
	recent, err := open(t, "0.1.6", "status-recent.json").Workers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(recent) != 1 || recent[0].Name != "rocinante" || recent[0].RunningJobs != 1 || !recent[0].OfflineSince.IsZero() {
		t.Fatalf("workers = %+v", recent)
	}
	if want := mustTime(t, "2026-12-16T19:42:13.002361692+01:00"); !recent[0].LastJobEnded.Equal(want) {
		t.Errorf("last job ended = %s, want %s", recent[0].LastJobEnded, want)
	}

	all, err := open(t, "0.1.6", "status.json").Workers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range all {
		if w.Name == "takt-2" && !w.OfflineSince.Equal(mustTime(t, "2026-12-15T14:13:51.509452729+01:00")) {
			t.Errorf("takt-2 offline since %s", w.OfflineSince)
		}
	}
}

func TestWorkers_ReadsAMachineTriremeEnlisted(t *testing.T) {
	busy, err := open(t, "0.2.0", "status-busy.json").Workers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	want := jobsystem.Worker{Name: "trireme-user-mmdzec", Online: true, RunningJobs: 1}
	if len(busy) != 2 || !reflect.DeepEqual(busy[1], want) {
		t.Fatalf("workers = %+v, want %+v second", busy, want)
	}

	recent, err := open(t, "0.2.0", "status-recent.json").Workers(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range recent {
		if w.Name == "trireme-user-mmdzec" && (w.RunningJobs != 0 || !w.LastJobEnded.Equal(mustTime(t, "2026-12-17T09:16:03.158350366+01:00"))) {
			t.Errorf("worker = %+v", w)
		}
	}
}

func TestDrain_SaysHowManyJobsWentBackToTheQueue(t *testing.T) {
	tests := []struct {
		release string
		output  string
		want    int
		wantErr bool
	}{
		{"0.1.6", "jobs-off-idle.txt", 0, false},
		{"0.1.6", "jobs-off-busy.txt", 2, false},
		{"0.1.6", "jobs-off-offline.txt", 0, false},
		{"0.2.0", "jobs-off-idle.txt", 0, false},
		{"0.2.0", "jobs-off-busy.txt", 1, false},
		{"0.2.0", "jobs-off-offline.txt", 0, false},
		{"0.2.0", "{ unexpected }", 0, true},
	}
	for _, tt := range tests {
		t.Run(tt.release+"/"+tt.output, func(t *testing.T) {
			a, err := takt.New(context.Background(), recorded(t, tt.release, map[string]string{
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
