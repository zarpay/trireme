package pool_test

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zarpay/trireme/internal/jobsystem"
	"github.com/zarpay/trireme/internal/pool"
	"github.com/zarpay/trireme/internal/provider"
	"github.com/zarpay/trireme/internal/state"
)

var (
	me    = provider.Owner{User: "Hans", Host: "box.local", Instance: "i1"}
	owned = me.Labels()
)

// settle runs a pass and waits for the launches it started.
func (w *world) settle() pool.Result {
	w.t.Helper()
	res := w.pass()
	w.engine.Wait()
	return res
}

func (w *world) machines() []state.Machine {
	w.t.Helper()
	ms, err := w.store.Machines(context.Background())
	if err != nil {
		w.t.Fatal(err)
	}
	return ms
}

func (w *world) kinds() []string {
	w.t.Helper()
	kinds := []string{}
	events := w.decisions()
	for i := len(events) - 1; i >= 0; i-- {
		kinds = append(kinds, events[i].Kind)
	}
	return kinds
}

func TestLaunch_EnlistsAMachineForWaitingWork(t *testing.T) {
	w := newLiveWorld(t, "")
	w.wait("job", 1, 2048)
	res := w.settle()

	want := []provider.Spec{{Type: "small", Name: "trireme-hans-r1", Labels: owned}}
	if got := w.provider.launched(); !reflect.DeepEqual(got, want) {
		t.Fatalf("launches = %+v, want %+v", got, want)
	}
	if got := res.Pass.Waiting[0].Outcome; got != "launching boat small as trireme-hans-r1" {
		t.Errorf("outcome = %q", got)
	}
	if !slices.Equal(w.provider.connected, []string{"trireme-hans-r1"}) || !slices.Equal(w.jobs.enlisted, []string{"trireme-hans-r1"}) {
		t.Errorf("connected %v, enlisted %v", w.provider.connected, w.jobs.enlisted)
	}
	ms := w.machines()
	if len(ms) != 1 || ms[0].State != state.MachineReady || ms[0].ProviderID != "bx_1" || ms[0].Type != "small" {
		t.Errorf("machines = %+v", ms)
	}
	if got, want := w.kinds(), []string{pool.KindLaunch, pool.KindEnlisted}; !slices.Equal(got, want) {
		t.Errorf("events = %v, want %v", got, want)
	}
}

func TestLaunch_CountsMachinesOnTheirWayAsCapacity(t *testing.T) {
	w := newLiveWorld(t, "")
	w.provider.hold = make(chan struct{})
	w.wait("a", 1, 2048)
	w.wait("b", 1, 6144)
	w.pass()
	w.advance(5 * time.Second)
	res := w.pass()

	if got := len(w.provider.launched()); got != 2 {
		t.Fatalf("launches = %d, want one for each work item", got)
	}
	outcomes := []string{res.Pass.Waiting[0].Outcome, res.Pass.Waiting[1].Outcome}
	if !slices.Equal(outcomes, []string{"waits for trireme-hans-r1 (launching)", "waits for trireme-hans-r2 (launching)"}) {
		t.Errorf("outcomes = %v", outcomes)
	}

	close(w.provider.hold)
	w.engine.Wait()
	w.advance(5 * time.Second)
	w.pass()
	if got := len(w.provider.launched()); got != 2 {
		t.Errorf("launches = %d after the machines joined, want no more while Takt places the work", got)
	}

	w.advance(time.Minute)
	w.jobs.work = w.jobs.work[1:]
	w.settle()
	if got := len(w.provider.launched()); got != 3 {
		t.Errorf("launches = %d, want a new one for work that still waits once the machines settled", got)
	}
}

func TestLaunch_RefusesNamesThatExist(t *testing.T) {
	tests := []struct {
		name   string
		config string
		before func(w *world)
		want   string
	}{
		{
			name:   "a Takt worker",
			before: func(w *world) { w.jobs.workers = append(w.jobs.workers, jobsystem.Worker{Name: "trireme-hans-r1"}) },
			want:   "trireme-hans-r2",
		},
		{
			name: "a machine at Boat",
			before: func(w *world) {
				w.provider.add(provider.Machine{ID: "bx_other", Name: "trireme-hans-r1", Labels: map[string]string{}})
			},
			want: "trireme-hans-r2",
		},
		{
			name:   "every try taken",
			config: "[machines]\nname = \"rocinante\"\n",
			before: func(w *world) { w.jobs.workers = append(w.jobs.workers, jobsystem.Worker{Name: "rocinante"}) },
			want:   "",
		},
		{
			name:   "against Takt's rules",
			config: "[machines]\nname = \"Trireme_{{seq}}\"\n",
			want:   "",
		},
		{
			name:   "local",
			config: "[machines]\nname = \"local\"\n",
			want:   "",
		},
		{
			name:   "from the values",
			config: "[machines]\nname = \"{{provider}}-{{type}}-{{host}}-{{seq}}\"\n",
			want:   "boat-small-box-1",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newLiveWorld(t, tt.config)
			if tt.before != nil {
				tt.before(w)
			}
			w.wait("job", 1, 2048)
			res := w.settle()

			launched := w.provider.launched()
			if tt.want != "" {
				if len(launched) != 1 || launched[0].Name != tt.want {
					t.Fatalf("launches = %+v, want %s", launched, tt.want)
				}
				return
			}
			if len(launched) != 0 {
				t.Fatalf("launched %+v, want the name refused", launched)
			}
			assertDecisions(t, res.Recorded, decision{pool.KindNameRefused, "job", "small"})
			if len(w.jobs.retired) != 0 || len(w.provider.deleted) != 0 {
				t.Errorf("touched a machine: retired %v, deleted %v", w.jobs.retired, w.provider.deleted)
			}
		})
	}
}

func TestLaunch_TakesANameItsOwnRecordLaunched(t *testing.T) {
	w := newLiveWorld(t, "[machines]\nname = \"trireme-hans\"\n")
	ctx := context.Background()
	if err := w.store.AddMachine(ctx, state.Machine{Name: "trireme-hans", Provider: "boat", Type: "small", State: state.MachineRetired, CreatedAt: w.now, UpdatedAt: w.now}); err != nil {
		t.Fatal(err)
	}
	w.jobs.workers = append(w.jobs.workers, jobsystem.Worker{Name: "trireme-hans"})
	w.wait("job", 1, 2048)
	w.settle()

	if launched := w.provider.launched(); len(launched) != 1 || launched[0].Name != "trireme-hans" {
		t.Errorf("launches = %+v", launched)
	}
}

func TestLaunch_FailureDeletesTheMachineAndBacksOff(t *testing.T) {
	tests := []struct {
		name     string
		breakIt  func(w *world)
		deleted  []string
		retired  []string
		stageMsg string
	}{
		{
			name:     "launch fails before Boat creates a machine",
			breakIt:  func(w *world) { w.provider.launchErr = errors.New("no capacity") },
			stageMsg: "launch of trireme-hans-r1 failed: no capacity",
		},
		{
			name: "machine never gets ready",
			breakIt: func(w *world) {
				w.provider.launchErr = errors.New("still provisioning")
				w.provider.createThenFail = true
			},
			deleted:  []string{"bx_1"},
			stageMsg: "launch of trireme-hans-r1 failed: still provisioning",
		},
		{
			name: "enlist fails after the worker joined",
			breakIt: func(w *world) {
				w.jobs.enlistErr = errors.New("trireme-hans-r1 is getting ready in Takt 3m0s after it joined")
				w.jobs.joinThenFail = true
			},
			deleted:  []string{"bx_1"},
			retired:  []string{"trireme-hans-r1"},
			stageMsg: "enlist of trireme-hans-r1 failed",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newLiveWorld(t, "")
			tt.breakIt(w)
			w.wait("job", 1, 2048)
			w.settle()

			if running := w.provider.running(); len(running) != 0 {
				t.Errorf("machines left running: %+v", running)
			}
			if !slices.Equal(w.provider.deleted, tt.deleted) || !slices.Equal(w.jobs.retired, tt.retired) {
				t.Errorf("deleted %v, retired %v; want %v, %v", w.provider.deleted, w.jobs.retired, tt.deleted, tt.retired)
			}
			if w.jobs.worker("trireme-hans-r1") {
				t.Error("the worker is still in Takt")
			}
			if ms := w.machines(); len(ms) != 0 {
				t.Errorf("machines on record = %+v, want none left", ms)
			}
			failed := w.decisions()[1]
			if failed.Kind != pool.KindFailed || !strings.Contains(failed.Detail, tt.stageMsg) {
				t.Errorf("failure = %+v, want %q", failed, tt.stageMsg)
			}

			launches := func() int { return len(w.provider.launched()) }
			for _, step := range []struct {
				after time.Duration
				want  int
			}{
				{30 * time.Second, 1},
				{31 * time.Second, 2},
				{time.Minute + 50*time.Second, 2},
				{11 * time.Second, 3},
			} {
				w.advance(step.after)
				w.settle()
				if launches() != step.want {
					t.Fatalf("at %s: launches = %d, want %d", w.time().Format(time.TimeOnly), launches(), step.want)
				}
			}
			last := w.decisions()
			if !slices.ContainsFunc(last, func(e state.Event) bool { return e.Kind == pool.KindBackoff && e.Type == "small" }) {
				t.Errorf("no backoff recorded in %v", w.kinds())
			}
		})
	}
}

func TestLaunch_SucceedingResetsTheBackoff(t *testing.T) {
	w := newLiveWorld(t, "")
	w.provider.launchErr = errors.New("no capacity")
	w.wait("job", 1, 2048)
	w.settle()
	w.provider.mu.Lock()
	w.provider.launchErr = nil
	w.provider.mu.Unlock()
	w.advance(time.Minute)
	w.settle()
	w.jobs.work = nil
	w.advance(time.Minute)
	w.wait("next", 1, 2048)
	w.settle()

	if got := len(w.provider.launched()); got != 3 {
		t.Errorf("launches = %d, want the third at once after a success", got)
	}
}

func TestStart_TakesUpWhatAnEarlierRunLeft(t *testing.T) {
	w := newLiveWorld(t, "")
	ctx := context.Background()
	add := func(name, st, id string) {
		t.Helper()
		if err := w.store.AddMachine(ctx, state.Machine{Name: name, Provider: "boat", Type: "small", ProviderID: id, State: st, CreatedAt: w.now, UpdatedAt: w.now}); err != nil {
			t.Fatal(err)
		}
	}
	add("trireme-hans-ready", state.MachineReady, "bx_ready")
	add("trireme-hans-half", state.MachineEnlisting, "bx_half")
	add("trireme-hans-lost", state.MachineLaunching, "")
	add("trireme-hans-gone", state.MachineLaunching, "")
	w.provider.add(provider.Machine{ID: "bx_ready", Name: "trireme-hans-ready", Labels: owned})
	w.provider.add(provider.Machine{ID: "bx_half", Name: "trireme-hans-half", Labels: owned})
	w.provider.add(provider.Machine{ID: "bx_lost", Name: "trireme-hans-lost", Labels: owned})
	w.provider.add(provider.Machine{ID: "bx_theirs", Name: "trireme-hans-gone", Labels: map[string]string{"trireme.user": "Hans"}})
	w.provider.add(provider.Machine{ID: "bx_other_host", Name: "trireme-hans-gone", Labels: map[string]string{"trireme.user": "Hans", "trireme.host": "laptop"}})

	if err := w.engine.Start(ctx, "test"); err != nil {
		t.Fatal(err)
	}

	if !slices.Equal(w.provider.connected, []string{"trireme-hans-ready"}) {
		t.Errorf("connected = %v", w.provider.connected)
	}
	slices.Sort(w.provider.deleted)
	if !slices.Equal(w.provider.deleted, []string{"bx_half", "bx_lost"}) {
		t.Errorf("deleted = %v", w.provider.deleted)
	}
	if len(w.provider.refusedDeletes) != 0 {
		t.Errorf("tried to delete machines without both labels: %v", w.provider.refusedDeletes)
	}
	ms := w.machines()
	if len(ms) != 1 || ms[0].Name != "trireme-hans-ready" {
		t.Errorf("machines = %+v, want only the ready one", ms)
	}
}

func TestLaunch_KeepsAMachineThatRunsAJobWhenItsEnlistFails(t *testing.T) {
	w := newLiveWorld(t, "")
	w.jobs.joinThenFail = true
	w.jobs.joinRunning = 1
	w.jobs.enlistErr = context.Canceled
	w.wait("job", 1, 2048)
	w.settle()

	if len(w.provider.deleted) != 0 || len(w.jobs.retired) != 0 {
		t.Errorf("deleted %v, retired %v; want the machine that runs a job kept", w.provider.deleted, w.jobs.retired)
	}
	if ms := w.machines(); len(ms) != 1 || ms[0].State != state.MachineReady {
		t.Errorf("machines = %+v, want it ready", ms)
	}
}

func TestLaunch_KeepsWithinMachinesMax(t *testing.T) {
	w := newLiveWorld(t, "[machines]\nmax = 1\n")
	w.wait("a", 1, 2048)
	w.wait("b", 1, 2048)
	w.settle()
	w.advance(time.Minute)
	w.settle()

	if got := len(w.provider.launched()); got != 1 {
		t.Errorf("launches = %d, want 1", got)
	}
}

func TestLaunch_AForwardThatHangsFailsAtTheLaunchDeadline(t *testing.T) {
	w := newLiveWorld(t, "")
	w.launchTimeout = 50 * time.Millisecond
	w.restart()
	w.provider.hangConnect = true
	w.wait("job", 1, 2048)
	done := make(chan struct{})
	go func() {
		w.settle()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the launch still waits on its forward")
	}

	if !slices.Equal(w.provider.deleted, []string{"bx_1"}) {
		t.Errorf("deleted = %v, want the machine whose forward hung", w.provider.deleted)
	}
	found := false
	for _, ev := range w.decisions() {
		if ev.Kind == pool.KindFailed && strings.Contains(ev.Detail, "connect of trireme-hans-r1 failed: the launch did not finish within 50ms") {
			found = true
		}
	}
	if !found {
		t.Errorf("no connect failure among %v", w.decisions())
	}
	w.advance(10 * time.Second)
	if got := w.pass().Pass.Waiting[0].Outcome; !strings.HasPrefix(got, "waits: boat small failed") {
		t.Errorf("outcome = %q, want a backoff", got)
	}
}
