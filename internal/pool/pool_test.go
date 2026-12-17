package pool_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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

var boatTypes = []provider.MachineType{
	{Name: "large", VCPU: 8, MemoryMB: 15564, HourlyUSD: 0.072, Traits: []string{"linux", "amd64"}, Available: true},
	{Name: "small", VCPU: 2, MemoryMB: 3891, HourlyUSD: 0.018, Traits: []string{"linux", "amd64"}, Available: true},
	{Name: "default", VCPU: 4, MemoryMB: 7782, HourlyUSD: 0.036, Traits: []string{"linux", "amd64"}, Available: true},
	{Name: "xlarge", VCPU: 16, MemoryMB: 31129, HourlyUSD: 0.2, Traits: []string{"linux", "amd64"}, Available: false},
}

type world struct {
	t        *testing.T
	dir      string
	dryRun   bool
	clock    sync.Mutex
	now      time.Time
	jobs     *fakeJobs
	provider *fakeProvider
	store    *state.Store
	engine   *pool.Engine
	rands    int
	// env is the environment Trireme runs in.
	env           []string
	joinTimeout   time.Duration
	launchTimeout time.Duration
}

// newWorld plans in a dry run.
func newWorld(t *testing.T, config string) *world {
	t.Helper()
	return build(t, config, true)
}

// newLiveWorld launches machines.
func newLiveWorld(t *testing.T, config string) *world {
	t.Helper()
	return build(t, config, false)
}

func build(t *testing.T, config string, dryRun bool) *world {
	t.Helper()
	w := &world{
		t:        t,
		dir:      t.TempDir(),
		dryRun:   dryRun,
		now:      time.Date(2026, 12, 16, 18, 0, 0, 0, time.UTC),
		jobs:     newFakeJobs(),
		provider: newFakeProvider(),
	}
	if err := os.WriteFile(w.path("config.toml"), []byte("[providers.boat]\n"+config), 0o644); err != nil {
		t.Fatal(err)
	}
	w.restart()
	return w
}

func (w *world) path(name string) string { return filepath.Join(w.dir, name) }

// restart opens the database again with a new engine, as a new process would.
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
		JoinTimeout:   w.joinTimeout,
		LaunchTimeout: w.launchTimeout,
		Owner:         me,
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

func (w *world) decisions() []state.Event {
	w.t.Helper()
	events, err := w.store.RecentEvents(context.Background(), 100)
	if err != nil {
		w.t.Fatal(err)
	}
	return events
}

// wait adds work the job system holds only for room, waiting since an hour ago.
func (w *world) wait(id string, cores, memoryMB int, traits ...string) {
	w.jobs.work = append(w.jobs.work, jobsystem.Work{
		ID:           id,
		Requirements: jobsystem.Requirements{Cores: cores, MemoryMB: memoryMB, Traits: traits},
		Source:       "/src/core",
		WaitingSince: w.now.Add(-time.Hour + time.Duration(len(w.jobs.work))*time.Minute),
		WaitsForRoom: true,
		Reason:       "rocinante: 0 of 12 cores free",
	})
}

type decision struct{ kind, work, typ string }

func summary(events []state.Event) []decision {
	out := []decision{}
	for _, e := range events {
		out = append(out, decision{e.Kind, e.Work, e.Type})
	}
	return out
}

func assertDecisions(t *testing.T, got []state.Event, want ...decision) {
	t.Helper()
	g := summary(got)
	if len(g) != len(want) {
		t.Fatalf("decisions = %+v, want %+v", g, want)
	}
	for _, d := range want {
		found := false
		for _, x := range g {
			if x == d {
				found = true
			}
		}
		if !found {
			t.Errorf("decisions = %+v, want %+v among them", g, d)
		}
	}
}

func TestPass_PicksTheCheapestTypeThatFits(t *testing.T) {
	tests := []struct {
		name     string
		cores    int
		memoryMB int
		traits   []string
		want     string
	}{
		{"small work", 1, 2048, nil, "small"},
		{"small fits what Takt leaves free on it", 1, 2048, nil, "small"},
		{"memory past what Takt leaves free on small", 1, 2560, nil, "default"},
		{"default fits what Takt leaves free on it", 1, 5888, nil, "default"},
		{"a 6 GB job does not fit default", 1, 6144, nil, "large"},
		{"large fits what Takt leaves free on it", 1, 13312, nil, "large"},
		{"a 14 GB job does not fit large", 1, 14336, nil, ""},
		{"cores past default", 6, 2048, []string{"linux", "amd64"}, "large"},
		{"cores only the unavailable xlarge has", 12, 2048, nil, ""},
		{"a trait no type has", 1, 2048, []string{"arm64"}, ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newWorld(t, "")
			w.wait("job", tt.cores, tt.memoryMB, tt.traits...)
			res := w.pass()

			if tt.want == "" {
				assertDecisions(t, res.Recorded, decision{pool.KindNoType, "job", ""})
				if got := res.Pass.Waiting[0].Outcome; got != "fits no machine type" {
					t.Errorf("outcome = %q", got)
				}
				return
			}
			assertDecisions(t, res.Recorded, decision{pool.KindPlanLaunch, "job", tt.want})
			if got, want := res.Pass.Waiting[0].Outcome, "would launch boat "+tt.want; got != want {
				t.Errorf("outcome = %q, want %q", got, want)
			}
		})
	}
}

func TestPass_LeavesWorkTheJobSystemIsAboutToStart(t *testing.T) {
	w := newWorld(t, "")
	w.jobs.work = []jobsystem.Work{{
		ID:           "fresh",
		Requirements: jobsystem.Requirements{Cores: 1, MemoryMB: 2048},
		WaitingSince: w.now.Add(-3 * time.Second),
		Reason:       "waits for rocinante: has room; starts in a moment",
	}}
	res := w.pass()
	assertDecisions(t, w.decisions())
	if got := res.Pass.Waiting[0].Outcome; got != "left to the job system for now" {
		t.Errorf("outcome = %q", got)
	}

	w.now = w.now.Add(10 * time.Second)
	res = w.pass()
	assertDecisions(t, w.decisions(), decision{pool.KindPlanLaunch, "fresh", "small"})
	if !strings.Contains(res.Recorded[0].Detail, "job system: waits for rocinante: has room") {
		t.Errorf("detail = %q", res.Recorded[0].Detail)
	}
}

func TestPass_CountsWorkHeldForRoomAtOnce(t *testing.T) {
	w := newWorld(t, "")
	w.jobs.work = []jobsystem.Work{{
		ID:           "held",
		Requirements: jobsystem.Requirements{Cores: 1, MemoryMB: 2048},
		WaitingSince: w.now,
		WaitsForRoom: true,
		Reason:       "a: 0 of 8 cores free · b: 0 of 4 cores free",
	}}
	w.pass()
	assertDecisions(t, w.decisions(), decision{pool.KindPlanLaunch, "held", "small"})
}

func TestPass_KeepsWithinMachinesMax(t *testing.T) {
	tests := []struct {
		name   string
		config string
		launch int
	}{
		{"default of 3", "", 3},
		{"max from config", "[machines]\nmax = 1\n", 1},
		{"max of 0 launches nothing", "[machines]\nmax = 0\n", 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newWorld(t, tt.config)
			for _, id := range []string{"a", "b", "c", "d"} {
				w.wait(id, 1, 2048)
			}
			w.pass()

			launches, full := 0, 0
			for _, e := range w.decisions() {
				switch e.Kind {
				case pool.KindPlanLaunch:
					launches++
				case pool.KindPoolFull:
					full++
				}
			}
			if launches != tt.launch || full != 4-tt.launch {
				t.Errorf("launches = %d, pool full = %d; want %d and %d", launches, full, tt.launch, 4-tt.launch)
			}
		})
	}
}

func TestPass_RecordsEachDecisionOnceAcrossRestarts(t *testing.T) {
	w := newWorld(t, "")
	w.wait("job", 1, 5120)
	w.pass()
	w.now = w.now.Add(5 * time.Second)
	w.restart()
	res := w.pass()

	if len(res.Recorded) != 0 {
		t.Errorf("recorded again after restart: %+v", res.Recorded)
	}
	assertDecisions(t, w.decisions(), decision{pool.KindPlanLaunch, "job", "default"})

	pass, ok, err := w.store.LastPass(context.Background())
	if err != nil || !ok {
		t.Fatalf("last pass = %v, %v", ok, err)
	}
	if !pass.At.Equal(w.now) || len(pass.Waiting) != 1 || pass.Waiting[0].Outcome != "would launch boat default" {
		t.Errorf("last pass = %+v", pass)
	}
}

func TestPass_RecordsAChangedDecision(t *testing.T) {
	w := newWorld(t, "[machines]\nmax = 0\n")
	w.wait("job", 1, 5120)
	w.pass()
	if err := os.WriteFile(w.path("config.toml"), []byte("[providers.boat]\n[machines]\nmax = 2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	w.pass()

	assertDecisions(t, w.decisions(),
		decision{pool.KindPoolFull, "job", "default"},
		decision{pool.KindPlanLaunch, "job", "default"})
}

func TestPass_RefreshesTheCatalogueWhenMissingOrADayOld(t *testing.T) {
	w := newWorld(t, "")
	w.pass()
	w.now = w.now.Add(23 * time.Hour)
	w.pass()
	if w.provider.refreshes != 1 {
		t.Fatalf("refreshes = %d, want 1", w.provider.refreshes)
	}

	w.now = w.now.Add(2 * time.Hour)
	w.provider.err = errors.New("boat is down")
	w.wait("job", 1, 2048)
	res := w.pass()
	assertDecisions(t, res.Recorded,
		decision{pool.KindCatalogStale, "", ""},
		decision{pool.KindPlanLaunch, "job", "small"})

	w.now = w.now.Add(time.Minute)
	w.pass()
	if w.provider.refreshes != 2 {
		t.Errorf("refreshes = %d, want no retry within the hour", w.provider.refreshes)
	}

	var cat struct {
		RefreshedAt time.Time `json:"refreshed_at"`
	}
	data, err := os.ReadFile(w.path("catalog.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(data, &cat); err != nil {
		t.Fatal(err)
	}
	if want := time.Date(2026, 12, 16, 18, 0, 0, 0, time.UTC); !cat.RefreshedAt.Equal(want) {
		t.Errorf("catalogue from %s, want the last good one from %s", cat.RefreshedAt, want)
	}
}

func TestPass_FailsWithoutAnyCatalogue(t *testing.T) {
	w := newWorld(t, "")
	w.provider.err = errors.New("boat is down")
	_, err := w.engine.Pass(context.Background())
	if err == nil || !strings.Contains(err.Error(), "boat is down") {
		t.Errorf("error = %v", err)
	}
}
