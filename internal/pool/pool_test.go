package pool_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zarpay/trireme/internal/config"
	"github.com/zarpay/trireme/internal/jobsystem"
	"github.com/zarpay/trireme/internal/pool"
	"github.com/zarpay/trireme/internal/provider"
	"github.com/zarpay/trireme/internal/state"
)

const first = "trireme-hans-r1"

var (
	me    = provider.Owner{User: "Hans", Host: "box.local", Instance: "i1"}
	owned = me.Labels()

	boatTypes = []provider.MachineType{
		{Name: "large", VCPU: 8, MemoryMB: 15564, HourlyUSD: 0.072, Traits: []string{"linux", "amd64"}, Available: true},
		{Name: "small", VCPU: 2, MemoryMB: 3891, HourlyUSD: 0.018, Traits: []string{"linux", "amd64"}, Available: true},
		{Name: "default", VCPU: 4, MemoryMB: 7782, HourlyUSD: 0.036, Traits: []string{"linux", "amd64"}, Available: true},
		{Name: "xlarge", VCPU: 16, MemoryMB: 31129, HourlyUSD: 0.2, Traits: []string{"linux", "amd64"}, Available: false},
	}
)

type world struct {
	t             *testing.T
	dir           string
	dryRun        bool
	env           []string
	joinTimeout   time.Duration
	launchTimeout time.Duration
	rands         int
	jobs          *fakeJobs
	provider      *fakeProvider
	store         *state.Store
	engine        *pool.Engine

	clock sync.Mutex
	now   time.Time
}

func newWorld(t *testing.T, cfg string) *world {
	t.Helper()
	w := &world{
		t:        t,
		dir:      t.TempDir(),
		now:      time.Date(2026, 12, 16, 18, 0, 0, 0, time.UTC),
		jobs:     &fakeJobs{},
		provider: newFakeProvider(),
	}
	w.write("config.toml", "[providers.boat]\n"+cfg)
	w.restart()
	return w
}

func newDryRun(t *testing.T, cfg string) *world {
	t.Helper()
	w := newWorld(t, cfg)
	w.dryRun = true
	w.restart()
	return w
}

func (w *world) path(name string) string { return filepath.Join(w.dir, name) }

func (w *world) write(name, content string) {
	w.t.Helper()
	if err := os.MkdirAll(filepath.Dir(w.path(name)), 0o755); err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(w.path(name), []byte(content), 0o644); err != nil {
		w.t.Fatal(err)
	}
}

func (w *world) restart() {
	w.t.Helper()
	if w.store != nil {
		if err := w.store.Close(); err != nil {
			w.t.Fatal(err)
		}
	}
	store, err := state.Open(w.path("trireme.db"))
	if err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(func() { store.Close() })
	w.store = store
	w.engine = pool.New(pool.Options{
		Jobs:      w.jobs,
		Providers: []provider.Provider{w.provider},
		Store:     store,
		Now:       w.time,
		Config: config.Layers{
			System: w.path("system.toml"),
			User:   w.path("config.toml"),
			Env:    func() []string { return w.env },
		},
		CatalogPath:   w.path("catalog.json"),
		DryRun:        w.dryRun,
		Owner:         me,
		JoinTimeout:   w.joinTimeout,
		LaunchTimeout: w.launchTimeout,
		Rand: func() string {
			w.rands++
			return fmt.Sprintf("r%d", w.rands)
		},
	})
}

func (w *world) time() time.Time {
	w.clock.Lock()
	defer w.clock.Unlock()
	return w.now
}

func (w *world) advance(d time.Duration) {
	w.clock.Lock()
	defer w.clock.Unlock()
	w.now = w.now.Add(d)
}

func (w *world) pass() pool.Result {
	w.t.Helper()
	res, err := w.engine.Pass(context.Background())
	if err != nil {
		w.t.Fatal(err)
	}
	return res
}

func (w *world) settle() pool.Result {
	w.t.Helper()
	res := w.pass()
	w.engine.Wait()
	return res
}

func (w *world) wait(id string, cores, memoryMB int, traits ...string) {
	w.waitFrom(id, "/src/core", cores, memoryMB, traits...)
}

func (w *world) waitFrom(id, source string, cores, memoryMB int, traits ...string) {
	w.jobs.work = append(w.jobs.work, jobsystem.Work{
		ID:           id,
		Requirements: jobsystem.Requirements{Cores: cores, MemoryMB: memoryMB, Traits: traits},
		Source:       source,
		WaitingSince: w.time().Add(-time.Hour + time.Duration(len(w.jobs.work))*time.Minute),
		WaitsForRoom: true,
		Reason:       "rocinante: 0 of 12 cores free",
	})
}

func outcomes(res pool.Result) []string {
	out := []string{}
	for _, item := range res.Pass.Waiting {
		out = append(out, item.Outcome)
	}
	return out
}

func (w *world) events() []state.Event {
	w.t.Helper()
	events, err := w.store.RecentEvents(context.Background(), 1000)
	if err != nil {
		w.t.Fatal(err)
	}
	slices.Reverse(events)
	return events
}

func (w *world) kinds() []string {
	kinds := []string{}
	for _, ev := range w.events() {
		kinds = append(kinds, ev.Kind)
	}
	return kinds
}

func (w *world) machines() []state.Machine {
	w.t.Helper()
	ms, err := w.store.Machines(context.Background())
	if err != nil {
		w.t.Fatal(err)
	}
	return ms
}

func (w *world) ready() {
	w.t.Helper()
	w.wait("job", 1, 2048)
	w.settle()
	w.jobs.work = nil
	if ms := w.machines(); len(ms) != 1 || ms[0].State != state.MachineReady {
		w.t.Fatalf("machines = %+v, want one ready", ms)
	}
}

func TestPlanner_Cheapest(t *testing.T) {
	tests := []struct {
		name     string
		cores    int
		memoryMB int
		traits   []string
		want     string
	}{
		{name: "small work", cores: 1, memoryMB: 2048, want: "small"},
		{name: "memory past what takt leaves on small", cores: 1, memoryMB: 2560, want: "default"},
		{name: "most of default", cores: 1, memoryMB: 5888, want: "default"},
		{name: "memory past what takt leaves on default", cores: 1, memoryMB: 6144, want: "large"},
		{name: "most of large", cores: 1, memoryMB: 13312, want: "large"},
		{name: "memory past every type", cores: 1, memoryMB: 14336},
		{name: "cores past default", cores: 6, memoryMB: 2048, traits: []string{"linux", "amd64"}, want: "large"},
		{name: "cores only an unavailable type has", cores: 12, memoryMB: 2048},
		{name: "trait no type has", cores: 1, memoryMB: 2048, traits: []string{"arm64"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newDryRun(t, "")
			w.wait("job", tt.cores, tt.memoryMB, tt.traits...)

			want := "fits no machine type"
			if tt.want != "" {
				want = "would launch boat " + tt.want
			}
			if got := outcomes(w.pass()); !slices.Equal(got, []string{want}) {
				t.Errorf("outcomes = %q, want %q", got, want)
			}
		})
	}
}

func TestPlanner_Place(t *testing.T) {
	fresh := func(waitsForRoom bool, waited time.Duration) func(*world) {
		return func(w *world) {
			w.jobs.work = []jobsystem.Work{{
				ID:           "job",
				Requirements: jobsystem.Requirements{Cores: 1, MemoryMB: 2048},
				WaitingSince: w.time().Add(-waited),
				WaitsForRoom: waitsForRoom,
			}}
		}
	}
	four := func(w *world) {
		for _, id := range []string{"a", "b", "c", "d"} {
			w.wait(id, 1, 2048)
		}
	}
	broken := func(project string) func(*world) {
		return func(w *world) {
			w.write("broken/trireme.toml", project)
			w.waitFrom("broken", w.path("broken"), 1, 2048)
			w.waitFrom("fine", w.dir, 1, 2048)
		}
	}
	tests := []struct {
		name   string
		config string
		env    []string
		setup  func(*world)
		want   []string
	}{
		{
			name:  "work takt is about to start",
			setup: fresh(false, 3*time.Second),
			want:  []string{"left to the job system for now"},
		},
		{
			name:  "work takt did not start in time",
			setup: fresh(false, 10*time.Second),
			want:  []string{"would launch boat small"},
		},
		{
			name:  "work takt holds for room",
			setup: fresh(true, 0),
			want:  []string{"would launch boat small"},
		},
		{
			name:  "default machines.max",
			setup: four,
			want:  []string{"would launch", "would launch", "would launch", "the pool is full (machines.max = 3)"},
		},
		{
			name:   "machines.max of 1",
			config: "[machines]\nmax = 1\n",
			setup:  four,
			want:   []string{"would launch", "the pool is full", "the pool is full", "the pool is full"},
		},
		{
			name:   "machines.max of 0",
			config: "[machines]\nmax = 0\n",
			setup:  func(w *world) { w.wait("job", 1, 2048) },
			want:   []string{"the pool is full (machines.max = 0)"},
		},
		{
			name:   "variable over machines.max",
			config: "[machines]\nmax = 0\n",
			env:    []string{"TRIREME_MACHINES_MAX=1"},
			setup:  func(w *world) { w.wait("job", 1, 2048) },
			want:   []string{"would launch boat small"},
		},
		{
			name:   "machines in the pool",
			config: "[machines]\nmax = 1\n",
			setup: func(w *world) {
				err := w.store.AddMachine(context.Background(), state.Machine{
					Name: "trireme-hans-up", Provider: "boat", Type: "small", Config: "other", State: state.MachineReady,
				})
				if err != nil {
					w.t.Fatal(err)
				}
				w.wait("job", 1, 2048)
			},
			want: []string{"the pool is full (machines.max = 1)"},
		},
		{
			name:  "unknown template in a project",
			setup: broken("[providers.boat]\nprovision = \"echo {{machine.nmae}}\"\n"),
			want: []string{
				"broken/trireme.toml: providers.boat.provision uses {{machine.nmae}}, an unknown template",
				"would launch boat small",
			},
		},
		{
			name:  "unset variable in a project",
			setup: broken("[providers.boat]\nimage = \"{{env.NOT_SET}}\"\n"),
			want:  []string{"broken/trireme.toml: providers.boat.image uses {{env.NOT_SET}}, but NOT_SET is not set", "would launch"},
		},
		{
			name:  "machine template in machines.name",
			setup: broken("[machines]\nname = \"t-{{machine.name}}\"\n"),
			want:  []string{"machines.name uses {{machine.name}}, an unknown template", "would launch"},
		},
		{
			name:  "account field in a project",
			setup: broken("[providers.boat]\norg = \"Other\"\n"),
			want:  []string{"broken/trireme.toml: a project sets only image and provision of a provider", "would launch"},
		},
		{
			name:  "broken toml in a project",
			setup: broken("[providers.boat\n"),
			want:  []string{"broken/trireme.toml: toml", "would launch"},
		},
		{
			name:  "pool setting in a project",
			setup: broken("[machines]\nmax = 10\n"),
			want:  []string{"broken/trireme.toml: machines.max, min, retire_idle_after and provision_timeout are for the whole pool", "would launch"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newDryRun(t, tt.config)
			w.env = tt.env
			tt.setup(w)

			got := outcomes(w.pass())
			matches := len(got) == len(tt.want)
			for i := 0; matches && i < len(got); i++ {
				matches = strings.Contains(got[i], tt.want[i])
			}
			if !matches {
				t.Errorf("outcomes = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestPlanner_Record(t *testing.T) {
	tests := []struct {
		name    string
		config  string
		between func(*world)
		want    []string
	}{
		{
			name:    "same decision after a restart",
			between: func(w *world) { w.restart() },
			want:    []string{pool.KindPlanLaunch},
		},
		{
			name:    "changed decision",
			config:  "[machines]\nmax = 0\n",
			between: func(w *world) { w.write("config.toml", "[providers.boat]\n[machines]\nmax = 2\n") },
			want:    []string{pool.KindPoolFull, pool.KindPlanLaunch},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newDryRun(t, tt.config)
			w.wait("job", 1, 5120)
			w.pass()
			w.advance(5 * time.Second)
			tt.between(w)
			w.pass()

			if got := w.kinds(); !slices.Equal(got, tt.want) {
				t.Errorf("events = %v, want %v", got, tt.want)
			}
			pass, ok, err := w.store.LastPass(context.Background())
			if err != nil || !ok || !pass.At.Equal(w.time()) || len(pass.Waiting) != 1 {
				t.Errorf("last pass = %+v, %v, %v; want this pass", pass, ok, err)
			}
		})
	}
}

func TestPlanner_Catalog(t *testing.T) {
	t.Run("refreshes once a day and keeps the old one on failure", func(t *testing.T) {
		w := newDryRun(t, "")
		w.pass()
		w.advance(23 * time.Hour)
		w.pass()
		if w.provider.refreshes != 1 {
			t.Fatalf("refreshes = %d, want 1", w.provider.refreshes)
		}

		w.advance(2 * time.Hour)
		w.provider.typesErr = errors.New("boat is down")
		w.wait("job", 1, 2048)
		if got := outcomes(w.pass()); !slices.Equal(got, []string{"would launch boat small"}) {
			t.Errorf("outcomes = %q, want the old catalogue used", got)
		}
		w.advance(time.Minute)
		w.pass()
		if w.provider.refreshes != 2 {
			t.Errorf("refreshes = %d, want no retry within the hour", w.provider.refreshes)
		}
		if !slices.Contains(w.kinds(), pool.KindCatalogStale) {
			t.Errorf("events = %v, want the stale catalogue reported", w.kinds())
		}
	})

	t.Run("fails without one", func(t *testing.T) {
		w := newDryRun(t, "")
		w.provider.typesErr = errors.New("boat is down")
		if _, err := w.engine.Pass(context.Background()); err == nil || !strings.Contains(err.Error(), "boat is down") {
			t.Errorf("pass error = %v, want the refresh error", err)
		}
	})
}

func TestPlanner_KeepMin(t *testing.T) {
	w := newWorld(t, "[machines]\nmin = 1\n")
	w.settle()
	w.advance(time.Minute)
	w.settle()

	if got := w.provider.launched(); len(got) != 1 || got[0].Name != first || got[0].Type != "small" {
		t.Errorf("launches = %+v, want one small machine", got)
	}
}

func TestPlanner_Claim(t *testing.T) {
	t.Run("machines on their way take waiting work", func(t *testing.T) {
		w := newWorld(t, "")
		w.provider.hold = make(chan struct{})
		w.wait("a", 1, 2048)
		w.wait("b", 1, 6144)
		w.pass()
		w.advance(5 * time.Second)
		res := w.pass()
		if want := []string{"waits for trireme-hans-r1 (launching)", "waits for trireme-hans-r2 (launching)"}; !slices.Equal(outcomes(res), want) {
			t.Errorf("outcomes = %q, want %q", outcomes(res), want)
		}

		close(w.provider.hold)
		w.engine.Wait()
		w.advance(5 * time.Second)
		w.pass()
		if got := len(w.provider.launched()); got != 2 {
			t.Errorf("launches = %d while takt places the work, want 2", got)
		}

		w.advance(time.Minute)
		w.jobs.work = w.jobs.work[1:]
		w.settle()
		if got := len(w.provider.launched()); got != 3 {
			t.Errorf("launches = %d once the machines settled, want 3", got)
		}
	})

	t.Run("machines take only work of their config", func(t *testing.T) {
		w := newWorld(t, "")
		w.provider.hold = make(chan struct{})
		t.Cleanup(func() { close(w.provider.hold); w.engine.Wait() })
		w.write("a/trireme.toml", "[providers.boat]\nimage = \"image-a\"\n")
		w.write("b/trireme.toml", "[providers.boat]\nimage = \"image-b\"\n")
		w.waitFrom("a1", w.path("a"), 1, 2048)
		w.pass()
		w.waitFrom("b1", w.path("b"), 1, 2048)
		w.advance(5 * time.Second)
		w.pass()
		w.waitFrom("a2", w.path("a"), 1, 2048)
		w.advance(5 * time.Second)
		res := w.pass()

		want := []string{"waits for trireme-hans-r1 (launching)", "waits for trireme-hans-r2 (launching)", "launching boat small as trireme-hans-r3"}
		if got := outcomes(res); !slices.Equal(got, want) {
			t.Errorf("outcomes = %q, want %q", got, want)
		}
	})
}
