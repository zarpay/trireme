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

func fakeTakt(t *testing.T, outputs map[string]string) *takt.Adapter {
	t.Helper()
	return takt.New(func(_ context.Context, args ...string) ([]byte, error) {
		cmd := strings.Join(args, " ")
		out, ok := outputs[cmd]
		if !ok {
			t.Errorf("unexpected takt %s", cmd)
			return nil, errors.New("unexpected command")
		}
		return []byte(out), nil
	})
}

func recording(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func parseTime(t *testing.T, s string) time.Time {
	t.Helper()
	at, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		t.Fatal(err)
	}
	return at
}

func TestAdapter_Work(t *testing.T) {
	tests := []struct {
		name   string
		status string
		want   []jobsystem.Work
	}{
		{
			name:   "queued",
			status: recording(t, "status.json"),
			want: []jobsystem.Work{{
				ID:           "20261217-090840-5a600d36",
				Requirements: jobsystem.Requirements{MemoryMB: 14336, Traits: []string{}},
				Source:       "/home/user/Source/zar/core",
				WaitingSince: parseTime(t, "2026-12-17T09:08:40.212129554+01:00"),
				Reason:       "waits for rocinante: 8.9 GB of 8.9 GB of the memory for jobs free, needs 14 GB",
			}},
		},
		{
			name:   "none queued",
			status: recording(t, "status-busy.json"),
			want:   []jobsystem.Work{},
		},
		{
			name: "room, container and here",
			status: `{"queued": [
				{"id": "room", "needs": {"cores": 2, "mem_mb": 4096, "features": ["browser"]}, "wait_reason": "a: 0 of 8 cores free", "wait_room": "a: 0 of 8 cores free"},
				{"id": "container", "container": {}, "needs": {"cores": 2, "features": ["cuda", "browser", "chrome"]}},
				{"id": "here", "here": true, "needs": {"cores": 1}},
				{"id": "docker", "needs": {"cores": 0, "mem_mb": 0}, "wait_reason": "rocinante: CPU 93% busy, needs 2 cores · trireme-hschne-odilcs: Docker has 3.8 GB memory (needs 7 GB) · b: needs 6 GB plus 963 MB spare · c: Docker has 2 cores (needs 4)"}
			]}`,
			want: []jobsystem.Work{
				{
					ID:           "room",
					Requirements: jobsystem.Requirements{Cores: 2, MemoryMB: 4096, Traits: []string{"browser"}},
					WaitsForRoom: true,
					Reason:       "a: 0 of 8 cores free",
				},
				{
					ID:           "container",
					Requirements: jobsystem.Requirements{Cores: 2, Traits: []string{"cuda"}},
				},
				{
					ID:           "docker",
					Requirements: jobsystem.Requirements{Cores: 4, MemoryMB: 7168, Traits: []string{}},
					Reason:       "rocinante: CPU 93% busy, needs 2 cores · trireme-hschne-odilcs: Docker has 3.8 GB memory (needs 7 GB) · b: needs 6 GB plus 963 MB spare · c: Docker has 2 cores (needs 4)",
				},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := fakeTakt(t, map[string]string{"status --json": tt.status}).Work(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Work() =\n%+v\nwant\n%+v", got, tt.want)
			}
		})
	}
}

func TestAdapter_Workers(t *testing.T) {
	rocinante := jobsystem.Worker{Name: "rocinante", Online: true, LastJobEnded: parseTime(t, "2026-12-17T09:08:07.717765989+01:00")}
	tests := []struct {
		name   string
		status string
		want   []jobsystem.Worker
	}{
		{
			name:   "busy",
			status: "status-busy.json",
			want:   []jobsystem.Worker{rocinante, {Name: "trireme-user-mmdzec", Online: true, RunningJobs: 1}},
		},
		{
			name:   "recent",
			status: "status-recent.json",
			want: []jobsystem.Worker{rocinante, {
				Name:         "trireme-user-mmdzec",
				Online:       true,
				LastJobEnded: parseTime(t, "2026-12-17T09:16:03.158350366+01:00"),
			}},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := fakeTakt(t, map[string]string{"status --json": recording(t, tt.status)}).Workers(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("Workers() =\n%+v\nwant\n%+v", got, tt.want)
			}
		})
	}
}

func TestAdapter_Enlist(t *testing.T) {
	outputs := map[string]string{
		"join-command --host 127.0.0.1": recording(t, "join-command.txt"),
		"status --json":                 `{"machines": [{"name": "trireme-hans-r1", "state": "ready", "online": true}]}`,
	}
	tests := []struct {
		name    string
		output  string
		err     error
		wantErr string
	}{
		{name: "joins"},
		{
			name:    "join fails",
			output:  "+ takt-install --token tkj_secret\ncurl: (7) connection refused",
			err:     errors.New("exit status 1"),
			wantErr: "tkj_…\ncurl: (7) connection refused",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var ran []string
			err := fakeTakt(t, outputs).Enlist(context.Background(), "trireme-hans-r1", func(_ context.Context, script string) ([]byte, error) {
				ran = append(ran, script)
				return []byte(tt.output), tt.err
			})
			if tt.wantErr == "" && err != nil {
				t.Fatal(err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Errorf("Enlist() error = %v, want it to contain %q", err, tt.wantErr)
			}
			wantPrefix, wantSuffix := `sh -c "$(curl -fsSk `, " takt-install --token tkj_secret --name trireme-hans-r1"
			if len(ran) != 1 || !strings.HasPrefix(ran[0], wantPrefix) || !strings.HasSuffix(ran[0], wantSuffix) {
				t.Errorf("ran %q, want the join line with the name at its end", ran)
			}
		})
	}
}

func TestAdapter_CheckName(t *testing.T) {
	tests := []struct {
		name string
		want bool
	}{
		{"trireme-hans-r1", true},
		{"a", true},
		{strings.Repeat("a", 63), true},
		{strings.Repeat("a", 64), false},
		{"local", false},
		{"Trireme", false},
		{"-a", false},
		{"a_b", false},
	}
	a := &takt.Adapter{}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if err := a.CheckName(tt.name); (err == nil) != tt.want {
				t.Errorf("CheckName(%q) = %v, want ok %v", tt.name, err, tt.want)
			}
		})
	}
}

func TestAdapter_Admits(t *testing.T) {
	tests := []struct {
		name     string
		r        jobsystem.Requirements
		memoryMB int
		vcpu     int
		want     bool
	}{
		{"most of 3.8 GB", jobsystem.Requirements{Cores: 2, MemoryMB: 2099}, 3891, 2, true},
		{"1 MB over", jobsystem.Requirements{Cores: 2, MemoryMB: 2100}, 3891, 2, false},
		{"5% headroom", jobsystem.Requirements{Cores: 1, MemoryMB: 13506}, 15564, 8, true},
		{"2 GB headroom cap", jobsystem.Requirements{Cores: 1, MemoryMB: 58931}, 62259, 32, true},
		{"too many cores", jobsystem.Requirements{Cores: 4, MemoryMB: 512}, 7782, 2, false},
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

func TestAdapter_Drain(t *testing.T) {
	tests := []struct {
		name    string
		output  string
		want    int
		wantErr bool
	}{
		{name: "idle", output: recording(t, "jobs-off-idle.txt")},
		{name: "busy", output: recording(t, "jobs-off-busy.txt"), want: 1},
		{name: "offline", output: recording(t, "jobs-off-offline.txt")},
		{name: "unknown output", output: "{ unexpected }", wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			a := fakeTakt(t, map[string]string{"machine set trireme-hans-r1 --jobs off": tt.output})
			got, err := a.Drain(context.Background(), "trireme-hans-r1")
			if (err != nil) != tt.wantErr || got != tt.want {
				t.Errorf("Drain() = %d, %v; want %d, error %v", got, err, tt.want, tt.wantErr)
			}
		})
	}
}
