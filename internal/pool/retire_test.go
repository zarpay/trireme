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

// ready launches a machine for one work item, lets the work go, and
// returns the machine's name.
func (w *world) ready() string {
	w.t.Helper()
	w.wait("job", 1, 2048)
	w.settle()
	w.jobs.work = nil
	ms := w.machines()
	if len(ms) != 1 || ms[0].State != state.MachineReady {
		w.t.Fatalf("machines = %+v, want one ready", ms)
	}
	return ms[0].Name
}

func (w *world) gone(name, id string) {
	w.t.Helper()
	if ms := w.machines(); slices.ContainsFunc(ms, func(m state.Machine) bool { return m.Name == name }) {
		w.t.Errorf("%s is still on record: %+v", name, ms)
	}
	if slices.ContainsFunc(w.provider.running(), func(m provider.Machine) bool { return m.ID == id }) {
		w.t.Errorf("%s still runs at Boat", id)
	}
	if w.jobs.worker(name) {
		w.t.Errorf("%s is still a worker in Takt", name)
	}
}

func (w *world) recorded(kind string) bool {
	return slices.Contains(w.kinds(), kind)
}

func TestRetire_DrainsAndRetiresAnIdleMachine(t *testing.T) {
	w := newLiveWorld(t, "[machines]\nretire_idle_after = \"30m\"\n")
	name := w.ready()
	w.advance(10 * time.Minute)
	w.jobs.set(name, func(wk *jobsystem.Worker) { wk.LastJobEnded = w.time() })

	w.advance(29 * time.Minute)
	w.pass()
	if len(w.jobs.drained) != 0 {
		t.Fatalf("drained %v 29 minutes after the last job ended", w.jobs.drained)
	}

	w.advance(time.Minute)
	w.pass()
	if !slices.Equal(w.jobs.drained, []string{name}) || !slices.Equal(w.jobs.retired, []string{name}) {
		t.Errorf("drained %v, retired %v", w.jobs.drained, w.jobs.retired)
	}
	if !slices.Equal(w.provider.deleted, []string{"bx_1"}) {
		t.Errorf("deleted = %v", w.provider.deleted)
	}
	w.gone(name, "bx_1")
	if got := w.kinds(); !slices.Equal(got[len(got)-2:], []string{pool.KindRetire, pool.KindDeleted}) {
		t.Errorf("events = %v", got)
	}
}

func TestRetire_NeverRetiresAMachineThatRunsWork(t *testing.T) {
	w := newLiveWorld(t, "")
	name := w.ready()
	w.jobs.set(name, func(wk *jobsystem.Worker) { wk.RunningJobs = 1 })
	for range 3 {
		w.advance(time.Hour)
		w.pass()
	}
	if len(w.jobs.drained) != 0 {
		t.Fatalf("drained %v while it ran work", w.jobs.drained)
	}

	w.jobs.set(name, func(wk *jobsystem.Worker) { wk.RunningJobs = 0 })
	w.advance(59 * time.Minute)
	w.pass()
	if len(w.jobs.drained) != 0 {
		t.Errorf("drained %v 59 minutes after it last ran work", w.jobs.drained)
	}
}

func TestRetire_KeepsAMachineThatGetsWorkAsItDrains(t *testing.T) {
	w := newLiveWorld(t, "")
	name := w.ready()
	w.jobs.landing = 1
	w.advance(time.Hour)
	w.pass()

	if !slices.Equal(w.jobs.drained, []string{name}) || !slices.Equal(w.jobs.undrained, []string{name}) {
		t.Errorf("drained %v, undrained %v", w.jobs.drained, w.jobs.undrained)
	}
	if len(w.provider.deleted) != 0 || len(w.jobs.retired) != 0 {
		t.Errorf("deleted %v, retired %v", w.provider.deleted, w.jobs.retired)
	}
	if ms := w.machines(); len(ms) != 1 || ms[0].State != state.MachineReady {
		t.Errorf("machines = %+v, want it ready", ms)
	}
	if !w.recorded(pool.KindKept) {
		t.Errorf("events = %v", w.kinds())
	}

	w.jobs.landing = 0
	w.advance(time.Minute)
	w.pass()
	if len(w.jobs.drained) != 1 {
		t.Errorf("drained again a minute after it was kept: %v", w.jobs.drained)
	}
}

func TestRetire_KeepsMachinesMinUp(t *testing.T) {
	w := newLiveWorld(t, "[machines]\nmin = 1\n")
	w.wait("a", 1, 2048)
	w.wait("b", 1, 2048)
	w.settle()
	w.jobs.work = nil
	w.advance(2 * time.Hour)
	w.settle()

	if len(w.provider.deleted) != 1 || len(w.machines()) != 1 {
		t.Errorf("deleted %v, machines %+v; want one of two kept", w.provider.deleted, w.machines())
	}
}

func TestRetire_LaunchesUpToMachinesMin(t *testing.T) {
	w := newLiveWorld(t, "[machines]\nmin = 1\n")
	w.settle()
	w.advance(time.Minute)
	w.settle()

	want := []provider.Spec{{Type: "small", Name: "trireme-hans-r1", Labels: owned}}
	if got := w.provider.launched(); !slices.EqualFunc(got, want, func(a, b provider.Spec) bool { return a.Name == b.Name && a.Type == b.Type }) {
		t.Errorf("launches = %+v, want %+v", got, want)
	}
}

func TestReconcile_DropsAMachineDeletedAtTheProvider(t *testing.T) {
	w := newLiveWorld(t, "")
	name := w.ready()
	w.provider.vanish("bx_1")
	w.pass()

	w.gone(name, "bx_1")
	if !w.recorded(pool.KindVanished) {
		t.Errorf("events = %v", w.kinds())
	}
	if !slices.Equal(w.provider.disconnected, []string{"bx_1"}) {
		t.Errorf("disconnected = %v, want its forward stopped", w.provider.disconnected)
	}
}

func TestReconcile_DeletesAMachineRemovedFromTheJobSystem(t *testing.T) {
	w := newLiveWorld(t, "")
	name := w.ready()
	w.jobs.remove(name)
	w.pass()

	w.gone(name, "bx_1")
	if !slices.Equal(w.provider.deleted, []string{"bx_1"}) {
		t.Errorf("deleted = %v", w.provider.deleted)
	}
	if !w.recorded(pool.KindRemoved) {
		t.Errorf("events = %v", w.kinds())
	}
}

func TestReconcile_RetiresMachinesItHasNoRecordOf(t *testing.T) {
	w := newLiveWorld(t, "")
	w.provider.add(provider.Machine{ID: "bx_lost", Name: "trireme-hans-lost", Labels: owned})
	w.provider.add(provider.Machine{ID: "bx_busy", Name: "trireme-hans-busy", Labels: owned})
	w.jobs.workers = append(w.jobs.workers,
		jobsystem.Worker{Name: "trireme-hans-lost", Online: true},
		jobsystem.Worker{Name: "trireme-hans-busy", Online: true, RunningJobs: 1})
	w.provider.add(provider.Machine{ID: "bx_other_host", Name: "trireme-hans-x", Labels: map[string]string{"trireme.user": "Hans", "trireme.host": "laptop"}})
	twin := provider.Owner{User: me.User, Host: me.Host, Instance: "i2"}
	w.provider.add(provider.Machine{ID: "bx_twin", Name: "trireme-hans-twin", Labels: twin.Labels()})
	w.provider.add(provider.Machine{ID: "bx_no_instance", Name: "trireme-hans-old", Labels: map[string]string{"trireme.user": "Hans", "trireme.host": "box.local"}})
	w.pass()

	if !slices.Equal(w.provider.deleted, []string{"bx_lost"}) || !slices.Equal(w.jobs.retired, []string{"trireme-hans-lost"}) {
		t.Errorf("deleted %v, retired %v; want only the idle lost machine", w.provider.deleted, w.jobs.retired)
	}
	if !w.recorded(pool.KindLost) {
		t.Errorf("events = %v", w.kinds())
	}

	w.jobs.set("trireme-hans-busy", func(wk *jobsystem.Worker) { wk.RunningJobs = 0 })
	w.pass()
	slices.Sort(w.provider.deleted)
	if !slices.Equal(w.provider.deleted, []string{"bx_busy", "bx_lost"}) {
		t.Errorf("deleted = %v, want the lost machine retired once its work ended", w.provider.deleted)
	}
}

func TestReconcile_RestartsTheForwardOfAnOfflineMachine(t *testing.T) {
	tests := []struct {
		name       string
		comesBack  bool
		connectErr error
		retired    bool
	}{
		{name: "it comes back", comesBack: true},
		{name: "it stays offline", retired: true},
		{name: "the forward fails", connectErr: errors.New("does not reach port 7743"), retired: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newLiveWorld(t, "")
			name := w.ready()
			w.jobs.set(name, func(wk *jobsystem.Worker) { wk.Online, wk.OfflineSince = false, w.time() })
			w.advance(time.Minute)
			w.pass()
			if len(w.provider.connected) != 1 {
				t.Fatalf("connected = %v after a minute offline, want no restart yet", w.provider.connected)
			}

			w.provider.connectErr = tt.connectErr
			w.advance(time.Minute)
			w.pass()
			if !slices.Equal(w.provider.connected, []string{name, name}) || !slices.Contains(w.provider.disconnected, "bx_1") {
				t.Fatalf("connected %v, disconnected %v; want the forward restarted", w.provider.connected, w.provider.disconnected)
			}
			if !w.recorded(pool.KindReconnect) {
				t.Errorf("events = %v", w.kinds())
			}

			if tt.comesBack {
				w.jobs.set(name, func(wk *jobsystem.Worker) { wk.Online, wk.OfflineSince = true, time.Time{} })
			}
			w.advance(2 * time.Minute)
			w.pass()
			if tt.retired {
				w.gone(name, "bx_1")
				if !w.recorded(pool.KindOffline) {
					t.Errorf("events = %v", w.kinds())
				}
				return
			}
			if len(w.provider.deleted) != 0 || len(w.machines()) != 1 {
				t.Errorf("deleted %v, machines %+v; want it kept", w.provider.deleted, w.machines())
			}
		})
	}
}

// leftBy records a machine as an earlier run left it, and its worker in
// Takt with running jobs, if worker is true.
func (w *world) leftBy(st string, worker bool, running int) string {
	w.t.Helper()
	name := "trireme-hans-left"
	if err := w.store.AddMachine(context.Background(), state.Machine{Name: name, Provider: "boat", Type: "small", ProviderID: "bx_left", State: st, CreatedAt: w.now, UpdatedAt: w.now}); err != nil {
		w.t.Fatal(err)
	}
	w.provider.add(provider.Machine{ID: "bx_left", Name: name, Labels: owned})
	if worker {
		w.jobs.workers = append(w.jobs.workers, jobsystem.Worker{Name: name, Online: true, RunningJobs: running})
	}
	return name
}

func TestStart_TakesUpAMachineLeftDrainingOrEnlisting(t *testing.T) {
	tests := []struct {
		name    string
		state   string
		worker  bool
		running int
		landing int
		kept    bool
	}{
		{name: "draining, gone from Takt", state: state.MachineDraining},
		{name: "draining and idle", state: state.MachineDraining, worker: true},
		{name: "draining with a job", state: state.MachineDraining, worker: true, running: 1, kept: true},
		{name: "draining, and a job lands as it drains again", state: state.MachineDraining, worker: true, landing: 1, kept: true},
		{name: "enlisting, not in Takt", state: state.MachineEnlisting},
		{name: "enlisting and idle", state: state.MachineEnlisting, worker: true},
		{name: "enlisting with a job", state: state.MachineEnlisting, worker: true, running: 1, kept: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newLiveWorld(t, "")
			name := w.leftBy(tt.state, tt.worker, tt.running)
			w.jobs.landing = tt.landing
			if err := w.engine.Start(context.Background(), "test"); err != nil {
				t.Fatal(err)
			}

			if !tt.kept {
				w.gone(name, "bx_left")
				return
			}
			if ms := w.machines(); len(ms) != 1 || ms[0].State != state.MachineReady {
				t.Errorf("machines = %+v, want it ready", ms)
			}
			if len(w.provider.deleted) != 0 || len(w.jobs.retired) != 0 {
				t.Errorf("deleted %v, retired %v; want it kept", w.provider.deleted, w.jobs.retired)
			}
			if !slices.Contains(w.jobs.undrained, name) {
				t.Errorf("undrained = %v, want its jobs on", w.jobs.undrained)
			}
			if !slices.Equal(w.provider.connected, []string{name}) {
				t.Errorf("connected = %v, want its forward started", w.provider.connected)
			}
		})
	}
}

func TestStart_KeepsAReadyMachineWhoseForwardFails(t *testing.T) {
	w := newLiveWorld(t, "")
	name := w.leftBy(state.MachineReady, true, 1)
	w.provider.connectErr = errors.New("no network yet")
	if err := w.engine.Start(context.Background(), "test"); err != nil {
		t.Fatal(err)
	}

	if ms := w.machines(); len(ms) != 1 || ms[0].State != state.MachineReady {
		t.Errorf("machines = %+v, want it ready", ms)
	}
	if len(w.provider.deleted) != 0 || len(w.jobs.retired) != 0 {
		t.Errorf("deleted %v, retired %v; want it kept", w.provider.deleted, w.jobs.retired)
	}

	w.provider.connectErr = nil
	w.jobs.set(name, func(wk *jobsystem.Worker) { wk.Online, wk.OfflineSince, wk.RunningJobs = false, w.time(), 0 })
	w.advance(2 * time.Minute)
	w.pass()
	if !w.recorded(pool.KindReconnect) || len(w.provider.deleted) != 0 {
		t.Errorf("events = %v, deleted %v; want the offline path to reconnect it", w.kinds(), w.provider.deleted)
	}
}

func TestRetire_RestoresAMachineWhenStoppedAsItDrains(t *testing.T) {
	w := newLiveWorld(t, "")
	name := w.ready()
	w.advance(time.Hour)
	ctx, cancel := context.WithCancel(context.Background())
	w.jobs.landing = 1
	w.jobs.onDrain = cancel
	_, _ = w.engine.Pass(ctx)

	if !slices.Equal(w.jobs.undrained, []string{name}) {
		t.Errorf("undrained = %v, want its jobs on again", w.jobs.undrained)
	}
	if ms := w.machines(); len(ms) != 1 || ms[0].State != state.MachineReady {
		t.Errorf("machines = %+v, want it ready", ms)
	}
}

func TestRetire_SkipsAMachineThatGotAJobAfterThePassLooked(t *testing.T) {
	w := newLiveWorld(t, "")
	name := w.ready()
	w.advance(time.Hour)
	w.jobs.afterWorkers = func() { w.jobs.set(name, func(wk *jobsystem.Worker) { wk.RunningJobs = 1 }) }
	w.pass()

	if len(w.jobs.drained) != 0 {
		t.Errorf("drained %v, which cuts the job that landed", w.jobs.drained)
	}
	if ms := w.machines(); len(ms) != 1 || ms[0].State != state.MachineReady {
		t.Errorf("machines = %+v, want it ready", ms)
	}
}

func TestReconcile_KeepsAMachineTheListingMissed(t *testing.T) {
	tests := []struct {
		name   string
		breaks func(*fakeProvider)
	}{
		{"the provider says it runs", func(p *fakeProvider) { p.unlisted["bx_1"] = true }},
		{"the provider does not answer", func(p *fakeProvider) {
			p.unlisted["bx_1"] = true
			p.aliveErr = errors.New("boat is down")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newLiveWorld(t, "")
			name := w.ready()
			tt.breaks(w.provider)
			w.pass()

			if ms := w.machines(); len(ms) != 1 || ms[0].State != state.MachineReady {
				t.Errorf("machines = %+v, want it kept", ms)
			}
			if len(w.jobs.retired) != 0 || !w.jobs.worker(name) {
				t.Errorf("retired %v from Takt, want it kept", w.jobs.retired)
			}
			if w.recorded(pool.KindVanished) {
				t.Errorf("events = %v", w.kinds())
			}
		})
	}
}

func TestReconcile_NeverCutsTheJobOfAVanishedMachine(t *testing.T) {
	w := newLiveWorld(t, "")
	name := w.ready()
	w.jobs.set(name, func(wk *jobsystem.Worker) { wk.RunningJobs = 1 })
	w.provider.vanish("bx_1")
	w.pass()

	if len(w.jobs.retired) != 0 {
		t.Fatalf("retired %v from Takt while it ran a job", w.jobs.retired)
	}
	if ms := w.machines(); len(ms) != 1 {
		t.Fatalf("machines = %+v, want the record kept", ms)
	}

	w.jobs.set(name, func(wk *jobsystem.Worker) { wk.RunningJobs = 0 })
	w.pass()
	w.gone(name, "bx_1")
}

func TestReconcile_DeletesAMachineStoppedAtTheProvider(t *testing.T) {
	w := newLiveWorld(t, "")
	name := w.ready()
	w.provider.unlisted["bx_1"] = true
	w.provider.stopped["bx_1"] = true
	w.pass()

	if !slices.Equal(w.provider.deleted, []string{"bx_1"}) {
		t.Errorf("deleted = %v, want the stopped machine's disk deleted", w.provider.deleted)
	}
	w.gone(name, "bx_1")
}

func TestReconcile_KeepsTheProvidersStopAheadOfLiveMachines(t *testing.T) {
	tests := []struct {
		name   string
		config string
		ttl    string
	}{
		{"the floor", "[machines]\nretire_idle_after = \"30m\"\n", "2h0m0s"},
		{"twice retire_idle_after", "[machines]\nretire_idle_after = \"3h\"\n", "6h0m0s"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newLiveWorld(t, tt.config)
			name := w.ready()
			w.jobs.set(name, func(wk *jobsystem.Worker) { wk.RunningJobs = 1 })
			w.pass()
			if got := w.provider.kept(); !slices.Equal(got, []string{"bx_1 " + tt.ttl}) {
				t.Fatalf("kept alive = %v, want bx_1 for %s", got, tt.ttl)
			}

			w.advance(time.Minute)
			w.pass()
			if got := len(w.provider.kept()); got != 1 {
				t.Errorf("kept alive %d times within a minute, want once", got)
			}

			for range 30 {
				w.advance(5 * time.Minute)
				w.pass()
			}
			if got := len(w.provider.kept()); got != 31 {
				t.Errorf("kept alive %d times in 150 minutes, want every 5 minutes", got)
			}
		})
	}
}

func TestReconcile_ReportsAFailedKeepAlive(t *testing.T) {
	w := newLiveWorld(t, "")
	w.provider.keepAliveErr = errors.New("boat is down")
	w.ready()
	w.pass()
	if !w.recorded(pool.KindKeepAliveFailed) {
		t.Errorf("events = %v", w.kinds())
	}
}

func TestPass_CleansUpWhenPlanningCannot(t *testing.T) {
	tests := []struct {
		name   string
		breaks func(*world)
	}{
		{"a broken user config", func(w *world) { w.write("config.toml", "[providers.boat]\nprovision = \"{{nope}}\"\n") }},
		{"no catalogue", func(w *world) {
			if err := os.Remove(w.path("catalog.json")); err != nil {
				w.t.Fatal(err)
			}
			w.provider.err = errors.New("boat is down")
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newLiveWorld(t, "[machines]\nretire_idle_after = \"30m\"\n")
			name := w.ready()
			w.pass()
			tt.breaks(w)
			w.advance(time.Hour)
			if _, err := w.engine.Pass(context.Background()); err == nil {
				t.Errorf("pass succeeded, want it to say what broke")
			}
			w.gone(name, "bx_1")
		})
	}
}

func TestPass_StopsActingOnAnUnsupportedJobSystem(t *testing.T) {
	w := newLiveWorld(t, "")
	w.ready()
	w.advance(time.Hour)
	w.jobs.checkErr = errors.New("takt 0.3.0 is not supported")
	w.wait("more", 1, 2048)
	if _, err := w.engine.Pass(context.Background()); err == nil || !strings.Contains(err.Error(), "0.3.0") {
		t.Errorf("pass error = %v, want the version", err)
	}
	if len(w.jobs.drained) != 0 || len(w.provider.launched()) != 1 {
		t.Errorf("drained %v, launched %v; want nothing done", w.jobs.drained, w.provider.launched())
	}
}

func TestReconcile_NeverCutsAJobThatLandsAfterThePassLooked(t *testing.T) {
	tests := []struct {
		name   string
		breaks func(w *world, name string)
	}{
		{"a machine the provider stopped", func(w *world, _ string) {
			w.provider.unlisted["bx_1"] = true
			w.provider.stopped["bx_1"] = true
		}},
		{"a machine that stays offline", func(w *world, name string) {
			w.jobs.set(name, func(wk *jobsystem.Worker) { wk.Online, wk.OfflineSince = false, w.time() })
			w.advance(2 * time.Minute)
			w.pass()
			w.advance(2 * time.Minute)
		}},
		{"a machine without a record", func(w *world, name string) {
			if err := w.store.SetMachine(context.Background(), name, state.MachineRetired, "", w.time()); err != nil {
				w.t.Fatal(err)
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newLiveWorld(t, "")
			name := w.ready()
			tt.breaks(w, name)
			w.jobs.afterWorkers = func() { w.jobs.set(name, func(wk *jobsystem.Worker) { wk.RunningJobs = 1 }) }
			w.pass()

			if len(w.jobs.retired) != 0 || len(w.provider.deleted) != 0 {
				t.Errorf("retired %v, deleted %v; want the machine that got a job kept", w.jobs.retired, w.provider.deleted)
			}
			if len(w.jobs.drained) != 0 {
				t.Errorf("drained %v, which sends the job back to the queue", w.jobs.drained)
			}
		})
	}
}

func TestReconcile_KeepsAMachineThatGetsAJobAsItGoes(t *testing.T) {
	w := newLiveWorld(t, "")
	name := w.ready()
	w.provider.unlisted["bx_1"] = true
	w.provider.stopped["bx_1"] = true
	w.jobs.landing = 1
	w.pass()

	if !slices.Equal(w.jobs.drained, []string{name}) || !slices.Equal(w.jobs.undrained, []string{name}) {
		t.Errorf("drained %v, undrained %v; want its jobs off, then on again", w.jobs.drained, w.jobs.undrained)
	}
	if len(w.jobs.retired) != 0 || len(w.provider.deleted) != 0 {
		t.Errorf("retired %v, deleted %v; want it kept", w.jobs.retired, w.provider.deleted)
	}
	if ms := w.machines(); len(ms) != 1 || ms[0].State != state.MachineReady {
		t.Errorf("machines = %+v, want it ready", ms)
	}
}

func TestPass_KeepsMachinesAliveWhileItCannotAct(t *testing.T) {
	tests := []struct {
		name   string
		breaks func(*world)
	}{
		{"the job system fails its check", func(w *world) { w.jobs.checkErr = errors.New("takt reached no coordinator") }},
		{"the provider's listing fails", func(w *world) { w.provider.listErr = errors.New("boat is down") }},
		{"no config ever resolved", func(w *world) {
			w.write("config.toml", "[providers.boat]\nprovision = \"{{nope}}\"\n")
			w.restart()
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newLiveWorld(t, "")
			w.ready()
			w.jobs.set("trireme-hans-r1", func(wk *jobsystem.Worker) { wk.RunningJobs = 1 })
			tt.breaks(w)
			before := len(w.provider.kept())
			for range 36 {
				w.advance(5 * time.Minute)
				_, _ = w.engine.Pass(context.Background())
			}

			got := w.provider.kept()[before:]
			if len(got) != 36 || got[35] != "bx_1 2h0m0s" {
				t.Errorf("kept alive %v over 3 hours, want bx_1 every 5 minutes", got)
			}
			if len(w.provider.deleted) != 0 {
				t.Errorf("deleted %v", w.provider.deleted)
			}
		})
	}
}

func TestDeleteFailed_StopsKeepingAMachineAliveItCannotDelete(t *testing.T) {
	tests := []struct {
		name       string
		workersErr error
		keptFor    time.Duration
	}{
		{name: "its worker is gone from Takt"},
		{name: "Takt cannot be read", workersErr: errors.New("takt reached no coordinator"), keptFor: 24 * time.Hour},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newLiveWorld(t, "[machines]\nretire_idle_after = \"30m\"\n")
			name := w.ready()
			w.provider.deleteErr = errors.New("the API key may not delete")
			w.advance(time.Hour)
			w.pass()
			if ms := w.machines(); len(ms) != 1 || ms[0].State != state.MachineFailed {
				t.Fatalf("machines = %+v, want it failed", ms)
			}

			w.jobs.workersErr = tt.workersErr
			failedAt := w.time()
			lastKept := time.Time{}
			for range 26 * 12 {
				w.advance(5 * time.Minute)
				before := len(w.provider.kept())
				_, _ = w.engine.Pass(context.Background())
				if len(w.provider.kept()) > before {
					lastKept = w.time()
				}
			}
			if got := lastKept.Sub(failedAt); got > tt.keptFor || (tt.keptFor > 0 && got < tt.keptFor-5*time.Minute) {
				t.Errorf("kept alive for %s after it failed, want %s", got, tt.keptFor)
			}
			if ms := w.machines(); len(ms) != 1 || ms[0].State != state.MachineAbandoned {
				t.Fatalf("machines = %+v, want it abandoned", ms)
			}
			if !w.recorded(pool.KindAbandoned) {
				t.Errorf("events = %v", w.kinds())
			}
			if n, err := w.store.PoolSize(context.Background()); err != nil || n != 0 {
				t.Errorf("pool size = %d, %v; want the abandoned machine out of the pool", n, err)
			}

			w.provider.vanish("bx_1")
			_, _ = w.engine.Pass(context.Background())
			w.jobs.workersErr = nil
			w.pass()
			w.gone(name, "bx_1")
		})
	}
}

func TestReconcile_DropsAnAbandonedMachineOnceItsTTLStopsIt(t *testing.T) {
	w := newLiveWorld(t, "[machines]\nretire_idle_after = \"30m\"\n")
	w.ready()
	w.provider.deleteErr = errors.New("the API key may not delete")
	for range 26 * 12 {
		w.advance(5 * time.Minute)
		_, _ = w.engine.Pass(context.Background())
	}
	if ms := w.machines(); len(ms) != 1 || ms[0].State != state.MachineAbandoned {
		t.Fatalf("machines = %+v, want it abandoned", ms)
	}

	w.provider.stopped["bx_1"] = true
	w.pass()
	if ms := w.machines(); len(ms) != 0 {
		t.Errorf("machines = %+v, want the stopped machine's record retired", ms)
	}
}

const abandonWithin = 24*time.Hour + 5*time.Minute

func TestDeleteFailed_CountsFromTheFirstFailureAcrossARestart(t *testing.T) {
	w := newLiveWorld(t, "[machines]\nretire_idle_after = \"30m\"\n")
	name := w.ready()
	w.provider.deleteErr = errors.New("the API key may not delete")
	w.advance(time.Hour)
	w.pass()
	failedAt := w.time()

	w.advance(12 * time.Hour)
	if err := w.store.SetMachine(context.Background(), name, state.MachineDraining, "", w.time()); err != nil {
		t.Fatal(err)
	}
	w.restart()
	if err := w.engine.Start(context.Background(), "test"); err != nil {
		t.Fatal(err)
	}
	for w.time().Sub(failedAt) < abandonWithin {
		w.advance(5 * time.Minute)
		_, _ = w.engine.Pass(context.Background())
	}
	if ms := w.machines(); len(ms) != 1 || ms[0].State != state.MachineAbandoned {
		t.Fatalf("machines = %+v 24 hours after the first failure, want it abandoned", ms)
	}
}

func TestReconcile_GivesUpAnOfflineMachineItKeeps(t *testing.T) {
	tests := []struct {
		name    string
		running int
		drain   error
	}{
		{name: "a stale job report", running: 1},
		{name: "a drain that fails", drain: errors.New("takt said something new")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newLiveWorld(t, "")
			name := w.ready()
			w.jobs.drainErr = tt.drain
			offline := w.time()
			w.jobs.set(name, func(wk *jobsystem.Worker) { wk.Online, wk.OfflineSince, wk.RunningJobs = false, offline, tt.running })
			for range 23 * 12 {
				w.advance(5 * time.Minute)
				w.pass()
			}
			if ms := w.machines(); len(ms) != 1 || ms[0].State != state.MachineReady {
				t.Fatalf("machines = %+v after 23 hours offline, want it kept", ms)
			}
			kept := 0
			for _, k := range w.kinds() {
				if k == pool.KindKept {
					kept++
				}
			}
			if kept > 23*4 || len(w.jobs.undrained) > 23*4 {
				t.Errorf("logged %d kept and %d undrains in 23 hours, want at most one every 15 minutes", kept, len(w.jobs.undrained))
			}

			for range 2 * 12 {
				w.advance(5 * time.Minute)
				w.pass()
			}
			if ms := w.machines(); len(ms) != 1 || ms[0].State != state.MachineAbandoned {
				t.Fatalf("machines = %+v, want it abandoned", ms)
			}
			if !w.recorded(pool.KindAbandoned) {
				t.Errorf("events = %v", w.kinds())
			}
			before := len(w.provider.kept())
			w.advance(time.Hour)
			w.pass()
			if got := len(w.provider.kept()); got != before {
				t.Errorf("kept alive %d more times after it was given up", got-before)
			}
			if len(w.provider.deleted) != 0 || len(w.jobs.retired) != 0 {
				t.Errorf("deleted %v, retired %v; want it left for a person to check", w.provider.deleted, w.jobs.retired)
			}
		})
	}
}
