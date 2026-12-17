package pool_test

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zarpay/trireme/internal/jobsystem"
	"github.com/zarpay/trireme/internal/pool"
	"github.com/zarpay/trireme/internal/provider"
	"github.com/zarpay/trireme/internal/state"
)

func (w *world) gone(name, id string) {
	w.t.Helper()
	if slices.ContainsFunc(w.machines(), func(m state.Machine) bool { return m.Name == name }) {
		w.t.Errorf("%s is still on record: %+v", name, w.machines())
	}
	w.provider.mu.Lock()
	_, exists := w.provider.machines[id]
	w.provider.mu.Unlock()
	if exists {
		w.t.Errorf("%s still exists at boat", id)
	}
	if w.jobs.worker(name) {
		w.t.Errorf("%s is still a worker in takt", name)
	}
}

func (w *world) offline() {
	w.jobs.set(first, func(wk *jobsystem.Worker) { wk.Online, wk.OfflineSince = false, w.time() })
}

func (w *world) state() string {
	w.t.Helper()
	ms := w.machines()
	if len(ms) != 1 {
		w.t.Fatalf("machines = %+v, want one", ms)
	}
	return ms[0].State
}

func TestEngine_Start(t *testing.T) {
	const name = "trireme-hans-left"
	tests := []struct {
		name       string
		state      string
		id         string
		labels     map[string]string
		worker     bool
		running    int
		landing    int
		connectErr error
		kept       bool
	}{
		{name: "ready", state: state.MachineReady, id: "bx_left", worker: true, kept: true},
		{name: "ready whose forward fails", state: state.MachineReady, id: "bx_left", worker: true, connectErr: errors.New("no network"), kept: true},
		{name: "launching without an id", state: state.MachineLaunching},
		{name: "launching, a machine of another trireme has its name", state: state.MachineLaunching, labels: map[string]string{"trireme.user": "Hans"}},
		{name: "provisioning", state: state.MachineProvisioning, id: "bx_left"},
		{name: "draining, gone from takt", state: state.MachineDraining, id: "bx_left"},
		{name: "draining and idle", state: state.MachineDraining, id: "bx_left", worker: true},
		{name: "draining with a job", state: state.MachineDraining, id: "bx_left", worker: true, running: 1, kept: true},
		{name: "draining as a job lands", state: state.MachineDraining, id: "bx_left", worker: true, landing: 1, kept: true},
		{name: "enlisting, not in takt", state: state.MachineEnlisting, id: "bx_left"},
		{name: "enlisting and idle", state: state.MachineEnlisting, id: "bx_left", worker: true},
		{name: "enlisting with a job", state: state.MachineEnlisting, id: "bx_left", worker: true, running: 1, kept: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newWorld(t, "", false)
			ctx := context.Background()
			if err := w.store.AddMachine(ctx, state.Machine{Name: name, Provider: "boat", Type: "small", ProviderID: tt.id, State: tt.state}); err != nil {
				t.Fatal(err)
			}
			labels := owned
			if tt.labels != nil {
				labels = tt.labels
			}
			w.provider.add(provider.Machine{ID: "bx_left", Name: name, Labels: labels})
			if tt.worker {
				w.jobs.workers = []jobsystem.Worker{{Name: name, Online: true, RunningJobs: tt.running}}
			}
			w.jobs.landing = tt.landing
			w.provider.connectErr = tt.connectErr
			if err := w.engine.Start(ctx, "test"); err != nil {
				t.Fatal(err)
			}

			if len(w.provider.refusedDeletes) != 0 {
				t.Errorf("tried to delete machines of another trireme: %v", w.provider.refusedDeletes)
			}
			switch {
			case tt.kept:
				if got := w.state(); got != state.MachineReady {
					t.Errorf("state = %s, want ready", got)
				}
				if len(w.provider.deleted) != 0 || len(w.jobs.retired) != 0 || !slices.Equal(w.provider.connected, []string{name}) {
					t.Errorf("deleted %v, retired %v, connected %v; want it kept and connected", w.provider.deleted, w.jobs.retired, w.provider.connected)
				}
				if tt.state != state.MachineReady && !slices.Contains(w.jobs.undrained, name) {
					t.Errorf("undrained = %v, want its jobs on", w.jobs.undrained)
				}
			case tt.labels != nil:
				if len(w.machines()) != 0 || len(w.provider.deleted) != 0 {
					t.Errorf("machines %+v, deleted %v; want the record retired and the machine left", w.machines(), w.provider.deleted)
				}
			default:
				w.gone(name, "bx_left")
			}
		})
	}
}

func TestEngine_Pass(t *testing.T) {
	tests := []struct {
		name    string
		breaks  func(*world)
		wantErr string
	}{
		{
			name:    "broken user config",
			breaks:  func(w *world) { w.write("config.toml", "[providers.boat]\nprovision = \"{{nope}}\"\n") },
			wantErr: "{{nope}}",
		},
		{
			name: "no catalogue",
			breaks: func(w *world) {
				if err := os.Remove(w.path("catalog.json")); err != nil {
					w.t.Fatal(err)
				}
				w.provider.typesErr = errors.New("boat is down")
			},
			wantErr: "boat is down",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newWorld(t, "[machines]\nretire_idle_after = \"30m\"\n", false)
			w.ready()
			tt.breaks(w)
			w.advance(time.Hour)
			if _, err := w.engine.Pass(context.Background()); err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("pass error = %v, want %q", err, tt.wantErr)
			}
			w.gone(first, "bx_1")
		})
	}
}

func TestEngine_Reconcile(t *testing.T) {
	tests := []struct {
		name   string
		config string
		change func(*world)
		kind   string
	}{
		{
			name:   "idle for retire_idle_after",
			config: "[machines]\nretire_idle_after = \"30m\"\n",
			change: func(w *world) {
				w.advance(10 * time.Minute)
				w.jobs.set(first, func(wk *jobsystem.Worker) { wk.LastJobEnded = w.time() })
				w.advance(30 * time.Minute)
			},
			kind: pool.KindRetire,
		},
		{
			name:   "idle for less than retire_idle_after",
			config: "[machines]\nretire_idle_after = \"30m\"\n",
			change: func(w *world) {
				w.advance(10 * time.Minute)
				w.jobs.set(first, func(wk *jobsystem.Worker) { wk.LastJobEnded = w.time() })
				w.advance(29 * time.Minute)
			},
		},
		{
			name: "runs a job",
			change: func(w *world) {
				w.jobs.set(first, func(wk *jobsystem.Worker) { wk.RunningJobs = 1 })
				w.advance(3 * time.Hour)
			},
		},
		{
			name:   "machines.min",
			config: "[machines]\nmin = 1\n",
			change: func(w *world) { w.advance(2 * time.Hour) },
		},
		{
			name:   "deleted at boat",
			change: func(w *world) { w.provider.vanish("bx_1") },
			kind:   pool.KindVanished,
		},
		{
			name:   "stopped at boat",
			change: func(w *world) { w.provider.unlisted["bx_1"], w.provider.stopped["bx_1"] = true, true },
			kind:   pool.KindVanished,
		},
		{
			name:   "missed by the listing",
			change: func(w *world) { w.provider.unlisted["bx_1"] = true },
		},
		{
			name: "missed by the listing while boat does not answer",
			change: func(w *world) {
				w.provider.unlisted["bx_1"] = true
				w.provider.aliveErr = errors.New("boat is down")
			},
		},
		{
			name:   "removed from takt",
			change: func(w *world) { w.jobs.workers = nil },
			kind:   pool.KindRemoved,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newWorld(t, tt.config, false)
			w.ready()
			tt.change(w)
			w.pass()

			if tt.kind != "" {
				w.gone(first, "bx_1")
				if !slices.Contains(w.kinds(), tt.kind) {
					t.Errorf("events = %v, want %s", w.kinds(), tt.kind)
				}
				return
			}
			if got := w.state(); got != state.MachineReady || len(w.jobs.drained) != 0 || len(w.provider.deleted) != 0 || !w.jobs.worker(first) {
				t.Errorf("state %s, drained %v, deleted %v; want it kept", got, w.jobs.drained, w.provider.deleted)
			}
		})
	}

	t.Run("machines without a record", func(t *testing.T) {
		w := newWorld(t, "", false)
		w.provider.add(provider.Machine{ID: "bx_lost", Name: "trireme-hans-lost", Labels: owned})
		w.provider.add(provider.Machine{ID: "bx_busy", Name: "trireme-hans-busy", Labels: owned})
		w.provider.add(provider.Machine{ID: "bx_other_host", Name: "trireme-hans-x", Labels: map[string]string{"trireme.user": "Hans", "trireme.host": "laptop"}})
		w.provider.add(provider.Machine{ID: "bx_twin", Name: "trireme-hans-twin", Labels: provider.Owner{User: me.User, Host: me.Host, Instance: "i2"}.Labels()})
		w.jobs.workers = []jobsystem.Worker{
			{Name: "trireme-hans-lost", Online: true},
			{Name: "trireme-hans-busy", Online: true, RunningJobs: 1},
		}
		w.pass()
		if !slices.Equal(w.provider.deleted, []string{"bx_lost"}) || !slices.Contains(w.kinds(), pool.KindLost) {
			t.Errorf("deleted %v, events %v; want only the idle lost machine", w.provider.deleted, w.kinds())
		}

		w.jobs.set("trireme-hans-busy", func(wk *jobsystem.Worker) { wk.RunningJobs = 0 })
		w.pass()
		if !slices.Equal(w.provider.deleted, []string{"bx_lost", "bx_busy"}) {
			t.Errorf("deleted = %v, want the busy one once its job ended", w.provider.deleted)
		}
	})
}

func TestEngine_Discard(t *testing.T) {
	landAfterLook := func(w *world) {
		w.jobs.afterWorkers = func() { w.jobs.set(first, func(wk *jobsystem.Worker) { wk.RunningJobs = 1 }) }
		w.pass()
	}
	tests := []struct {
		name    string
		run     func(*world)
		drained bool
	}{
		{
			name: "job lands during the drain",
			run: func(w *world) {
				w.ready()
				w.jobs.landing = 1
				w.advance(time.Hour)
				w.pass()
				w.jobs.landing = 0
				w.advance(time.Minute)
				w.pass()
			},
			drained: true,
		},
		{
			name: "trireme stops during the drain",
			run: func(w *world) {
				w.ready()
				w.advance(time.Hour)
				ctx, cancel := context.WithCancel(context.Background())
				w.jobs.landing, w.jobs.onDrain = 1, cancel
				_, _ = w.engine.Pass(ctx)
			},
			drained: true,
		},
		{
			name: "job lands on an idle machine after the pass looked",
			run: func(w *world) {
				w.ready()
				w.advance(time.Hour)
				landAfterLook(w)
			},
		},
		{
			name: "job lands on a stopped machine after the pass looked",
			run: func(w *world) {
				w.ready()
				w.provider.unlisted["bx_1"], w.provider.stopped["bx_1"] = true, true
				landAfterLook(w)
			},
		},
		{
			name: "job lands on an offline machine after the pass looked",
			run: func(w *world) {
				w.ready()
				w.offline()
				w.advance(2 * time.Minute)
				w.pass()
				w.advance(2 * time.Minute)
				landAfterLook(w)
			},
		},
		{
			name: "job lands on a machine without a record after the pass looked",
			run: func(w *world) {
				w.ready()
				if err := w.store.SetMachine(context.Background(), first, state.MachineRetired, "", w.time()); err != nil {
					w.t.Fatal(err)
				}
				landAfterLook(w)
			},
		},
		{
			name: "deleted machine runs a job",
			run: func(w *world) {
				w.ready()
				w.jobs.set(first, func(wk *jobsystem.Worker) { wk.RunningJobs = 1 })
				w.provider.vanish("bx_1")
				w.pass()
			},
		},
		{
			name: "enlist fails while the worker runs a job",
			run: func(w *world) {
				w.jobs.joinThenFail, w.jobs.joinRunning, w.jobs.enlistErr = true, 1, context.Canceled
				w.wait("job", 1, 2048)
				w.settle()
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newWorld(t, "", false)
			tt.run(w)

			if len(w.jobs.retired) != 0 || len(w.provider.deleted) != 0 || !w.jobs.worker(first) {
				t.Errorf("retired %v, deleted %v; want the worker kept", w.jobs.retired, w.provider.deleted)
			}
			for _, m := range w.machines() {
				if m.State != state.MachineReady {
					t.Errorf("%s is %s, want ready", m.Name, m.State)
				}
			}
			drained := slices.Equal(w.jobs.drained, []string{first}) && slices.Contains(w.jobs.undrained, first)
			if tt.drained != drained || (!tt.drained && len(w.jobs.drained) != 0) {
				t.Errorf("drained %v, undrained %v; want drained and undrained once: %v", w.jobs.drained, w.jobs.undrained, tt.drained)
			}
		})
	}
}

func TestEngine_Offline(t *testing.T) {
	tests := []struct {
		name         string
		unknownSince bool
		comesBack    bool
		connectErr   error
	}{
		{name: "comes back", comesBack: true},
		{name: "stays offline"},
		{name: "forward fails", connectErr: errors.New("does not reach port 7743")},
		{name: "offline since unknown", unknownSince: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newWorld(t, "", false)
			w.ready()
			if tt.unknownSince {
				w.jobs.set(first, func(wk *jobsystem.Worker) { wk.Online, wk.OfflineSince = false, time.Time{} })
				w.pass()
				if got := w.state(); got != state.MachineReady || !slices.Equal(w.provider.connected, []string{first, first}) {
					t.Errorf("state %s, connected %v; want the forward restarted and the machine kept", got, w.provider.connected)
				}
				return
			}
			w.offline()
			w.advance(time.Minute)
			w.pass()
			if len(w.provider.connected) != 1 {
				t.Fatalf("connected = %v after a minute offline, want no restart yet", w.provider.connected)
			}

			w.provider.connectErr = tt.connectErr
			w.advance(time.Minute)
			w.pass()
			if !slices.Equal(w.provider.connected, []string{first, first}) || !slices.Contains(w.kinds(), pool.KindReconnect) {
				t.Fatalf("connected %v, events %v; want the forward restarted", w.provider.connected, w.kinds())
			}

			if tt.comesBack {
				w.jobs.set(first, func(wk *jobsystem.Worker) { wk.Online, wk.OfflineSince = true, time.Time{} })
			}
			w.advance(2 * time.Minute)
			w.pass()
			if tt.comesBack {
				if got := w.state(); got != state.MachineReady || len(w.provider.deleted) != 0 {
					t.Errorf("state %s, deleted %v; want it kept", got, w.provider.deleted)
				}
				return
			}
			w.gone(first, "bx_1")
			if !slices.Contains(w.kinds(), pool.KindOffline) {
				t.Errorf("events = %v, want %s", w.kinds(), pool.KindOffline)
			}
		})
	}
}

func TestEngine_KeepAlive(t *testing.T) {
	tests := []struct {
		name   string
		config string
		breaks func(*world)
		ttl    string
	}{
		{name: "floor", config: "[machines]\nretire_idle_after = \"30m\"\n", ttl: "2h0m0s"},
		{name: "twice retire_idle_after", config: "[machines]\nretire_idle_after = \"3h\"\n", ttl: "6h0m0s"},
		{name: "takt cannot be read", breaks: func(w *world) { w.jobs.workersErr = errors.New("no coordinator") }, ttl: "2h0m0s"},
		{name: "listing fails", breaks: func(w *world) { w.provider.listErr = errors.New("boat is down") }, ttl: "2h0m0s"},
		{
			name: "no config ever resolved",
			breaks: func(w *world) {
				w.write("config.toml", "[providers.boat]\nprovision = \"{{nope}}\"\n")
				w.restart()
			},
			ttl: "2h0m0s",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newWorld(t, tt.config, false)
			w.ready()
			w.jobs.set(first, func(wk *jobsystem.Worker) { wk.RunningJobs = 1 })
			if tt.breaks != nil {
				tt.breaks(w)
			}
			for range 36 {
				w.advance(5 * time.Minute)
				_, _ = w.engine.Pass(context.Background())
			}
			w.advance(time.Minute)
			_, _ = w.engine.Pass(context.Background())

			got := w.provider.kept()
			if len(got) != 36 || got[35] != "bx_1 "+tt.ttl {
				t.Errorf("kept alive %v over 3 hours, want bx_1 for %s every 5 minutes", got, tt.ttl)
			}
			if len(w.provider.deleted) != 0 {
				t.Errorf("deleted %v", w.provider.deleted)
			}
		})
	}

	t.Run("reports a failure", func(t *testing.T) {
		w := newWorld(t, "", false)
		w.provider.keepAliveErr = errors.New("boat is down")
		w.ready()
		w.pass()
		if !slices.Contains(w.kinds(), pool.KindKeepAliveFailed) {
			t.Errorf("events = %v, want %s", w.kinds(), pool.KindKeepAliveFailed)
		}
	})
}

func TestEngine_Abandon(t *testing.T) {
	abandoned := func(w *world) {
		w.t.Helper()
		if got := w.state(); got != state.MachineAbandoned || !slices.Contains(w.kinds(), pool.KindAbandoned) {
			w.t.Fatalf("state %s, events %v; want it abandoned", got, w.kinds())
		}
		if n, err := w.store.PoolSize(context.Background()); err != nil || n != 0 {
			w.t.Errorf("pool size = %d, %v; want it out of the pool", n, err)
		}
	}

	offline := []struct {
		name     string
		running  int
		drainErr error
	}{
		{name: "offline with a stale job report", running: 1},
		{name: "offline and the drain fails", drainErr: errors.New("takt said something new")},
	}
	for _, tt := range offline {
		t.Run(tt.name, func(t *testing.T) {
			w := newWorld(t, "", false)
			w.ready()
			w.jobs.drainErr = tt.drainErr
			w.offline()
			w.jobs.set(first, func(wk *jobsystem.Worker) { wk.RunningJobs = tt.running })
			for range 23 * 12 {
				w.advance(5 * time.Minute)
				w.pass()
			}
			if got := w.state(); got != state.MachineReady {
				t.Fatalf("state = %s after 23 hours offline, want ready", got)
			}
			if len(w.jobs.undrained) > 23*4 {
				t.Errorf("undrained %d times in 23 hours, want at most every 15 minutes", len(w.jobs.undrained))
			}

			for range 2 * 12 {
				w.advance(5 * time.Minute)
				w.pass()
			}
			abandoned(w)
			before := len(w.provider.kept())
			w.advance(time.Hour)
			w.pass()
			if got := len(w.provider.kept()); got != before || len(w.provider.deleted) != 0 || len(w.jobs.retired) != 0 {
				t.Errorf("kept alive %d more times, deleted %v, retired %v; want it left alone", got-before, w.provider.deleted, w.jobs.retired)
			}
		})
	}

	failDelete := func(w *world) {
		w.ready()
		w.provider.deleteErr = errors.New("the api key may not delete")
		w.advance(time.Hour)
		w.pass()
	}
	undeletable := []struct {
		name       string
		fail       func(*world)
		workersErr error
		keptFor    time.Duration
	}{
		{name: "undeletable and gone from takt", fail: failDelete},
		{name: "undeletable while takt cannot be read", fail: failDelete, workersErr: errors.New("no coordinator"), keptFor: 24 * time.Hour},
		{
			name: "launch lost its boat id while boat cannot list",
			fail: func(w *world) {
				w.provider.hold = make(chan struct{})
				w.provider.launchErr, w.provider.createThenFail, w.provider.lostID = errors.New("timed out"), true, true
				w.wait("job", 1, 2048)
				w.pass()
				w.jobs.work = nil
				w.provider.listErr = errors.New("boat is down")
				close(w.provider.hold)
				w.engine.Wait()
			},
		},
	}
	for _, tt := range undeletable {
		t.Run(tt.name, func(t *testing.T) {
			w := newWorld(t, "[machines]\nretire_idle_after = \"30m\"\n", false)
			tt.fail(w)
			if got := w.state(); got != state.MachineFailed {
				t.Fatalf("state = %s, want failed", got)
			}

			w.jobs.workersErr = tt.workersErr
			failedAt := w.time()
			lastKept := failedAt
			for range 26 * 12 {
				w.advance(5 * time.Minute)
				before := len(w.provider.kept())
				_, _ = w.engine.Pass(context.Background())
				if len(w.provider.kept()) > before {
					lastKept = w.time()
				}
			}
			if got := lastKept.Sub(failedAt); got > tt.keptFor || got < tt.keptFor-5*time.Minute {
				t.Errorf("kept alive for %s after it failed, want %s", got, tt.keptFor)
			}
			abandoned(w)

			w.jobs.workersErr, w.provider.listErr = nil, nil
			w.pass()
			if got := w.state(); got != state.MachineAbandoned {
				t.Errorf("state = %s while boat still has it, want abandoned", got)
			}
			w.provider.vanish("bx_1")
			w.pass()
			w.gone(first, "bx_1")
		})
	}

	t.Run("first failure counts across a restart", func(t *testing.T) {
		w := newWorld(t, "[machines]\nretire_idle_after = \"30m\"\n", false)
		w.ready()
		w.provider.deleteErr = errors.New("the api key may not delete")
		w.advance(time.Hour)
		w.pass()
		failedAt := w.time()

		w.advance(12 * time.Hour)
		if err := w.store.SetMachine(context.Background(), first, state.MachineDraining, "", w.time()); err != nil {
			t.Fatal(err)
		}
		w.restart()
		if err := w.engine.Start(context.Background(), "test"); err != nil {
			t.Fatal(err)
		}
		for w.time().Sub(failedAt) < 24*time.Hour+5*time.Minute {
			w.advance(5 * time.Minute)
			_, _ = w.engine.Pass(context.Background())
		}
		abandoned(w)
	})
}
