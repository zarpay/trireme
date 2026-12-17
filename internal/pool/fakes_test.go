package pool_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zarpay/trireme/internal/jobsystem"
	"github.com/zarpay/trireme/internal/jobsystem/takt"
	"github.com/zarpay/trireme/internal/provider"
)

type fakeJobs struct {
	work []jobsystem.Work

	mu        sync.Mutex
	workers   []jobsystem.Worker
	enlistErr error
	// joinThenFail leaves the worker joined but not ready, as a join line
	// that dies half way does.
	joinThenFail bool
	// joinRunning is how many jobs a worker that joinThenFail leaves
	// runs, as when Takt gives it work while the enlist still polls.
	joinRunning int
	// afterWorkers runs once, after the next Workers call, as a change in
	// Takt between two reads does.
	afterWorkers func()
	// onDrain runs as Drain turns jobs off, as a SIGTERM that arrives then
	// does.
	onDrain  func()
	enlisted []string
	retired  []string
	// landing is how many jobs Takt has placed on a worker when it is
	// drained, as when work lands between a pass and the drain.
	landing   int
	drained   []string
	undrained []string
	checkErr  error
	// workersErr fails Workers, as a coordinator that does not answer does.
	workersErr error
	// drainErr fails Drain, as output Trireme does not know does.
	drainErr error
}

func newFakeJobs() *fakeJobs {
	return &fakeJobs{work: []jobsystem.Work{}, workers: []jobsystem.Worker{}}
}

func (f *fakeJobs) Check(context.Context) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.checkErr
}

func (f *fakeJobs) Work(context.Context) ([]jobsystem.Work, error) { return f.work, nil }

func (f *fakeJobs) Workers(ctx context.Context) ([]jobsystem.Worker, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f.mu.Lock()
	if f.workersErr != nil {
		defer f.mu.Unlock()
		return nil, f.workersErr
	}
	workers := slices.Clone(f.workers)
	after := f.afterWorkers
	f.afterWorkers = nil
	f.mu.Unlock()
	if after != nil {
		after()
	}
	return workers, nil
}

// The fake applies Takt's rules for names and room.
var taktRules = &takt.Adapter{}

func (f *fakeJobs) CheckName(name string) error { return taktRules.CheckName(name) }

func (f *fakeJobs) Admits(r jobsystem.Requirements, memoryMB, vcpu int) bool {
	return taktRules.Admits(r, memoryMB, vcpu)
}

func (f *fakeJobs) CoordinatorPort() int { return 7743 }

func (f *fakeJobs) Enlist(ctx context.Context, name string, on jobsystem.Shell) error {
	if _, err := on(ctx, "join "+name); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.enlisted = append(f.enlisted, name)
	if f.joinThenFail {
		f.workers = append(f.workers, jobsystem.Worker{Name: name, Online: f.joinRunning > 0, RunningJobs: f.joinRunning})
	}
	if f.enlistErr != nil {
		return f.enlistErr
	}
	f.workers = append(f.workers, jobsystem.Worker{Name: name, Online: true})
	return nil
}

func (f *fakeJobs) Retire(ctx context.Context, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.retired = append(f.retired, name)
	f.workers = slices.DeleteFunc(f.workers, func(w jobsystem.Worker) bool { return w.Name == name })
	return nil
}

func (f *fakeJobs) Drain(ctx context.Context, name string) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	f.mu.Lock()
	f.drained = append(f.drained, name)
	landing, onDrain, drainErr := f.landing, f.onDrain, f.drainErr
	f.mu.Unlock()
	if onDrain != nil {
		onDrain()
	}
	return landing, drainErr
}

func (f *fakeJobs) Undrain(ctx context.Context, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.undrained = append(f.undrained, name)
	return nil
}

// set changes the worker named name, as the job system would.
func (f *fakeJobs) set(name string, change func(*jobsystem.Worker)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.workers {
		if f.workers[i].Name == name {
			change(&f.workers[i])
		}
	}
}

func (f *fakeJobs) remove(name string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.workers = slices.DeleteFunc(f.workers, func(w jobsystem.Worker) bool { return w.Name == name })
}

func (f *fakeJobs) worker(name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.ContainsFunc(f.workers, func(w jobsystem.Worker) bool { return w.Name == name })
}

type fakeProvider struct {
	types     []provider.MachineType
	err       error
	refreshes int

	mu       sync.Mutex
	machines map[string]provider.Machine
	ids      int
	// hold, when set, keeps each launch waiting until it is closed.
	hold      chan struct{}
	launchErr error
	// createThenFail makes a failed launch leave a machine behind, as a
	// machine that never gets ready does.
	createThenFail bool
	// failScript makes a script that contains it fail, after it printed
	// "provisioning failed".
	failScript string
	// hangScript makes a script that contains it run until its context
	// ends, as a script stuck on the network does.
	hangScript string
	ran        []string
	launches   []provider.Spec
	connectErr error
	// hangConnect makes Connect wait until its context ends, as a probe
	// over an ssh that hangs does.
	hangConnect    bool
	connected      []string
	disconnected   []string
	deleted        []string
	refusedDeletes []string
	// unlisted machines run but List misses them, as a page of a listing
	// can.
	unlisted map[string]bool
	// stopped machines exist but run no more, as one Boat stopped at its
	// TTL.
	stopped  map[string]bool
	aliveErr error
	listErr  error
	// keptAlive holds each KeepAlive as "id ttl".
	keptAlive    []string
	keepAliveErr error
	// deleteErr fails every Delete, as an API key without the right to
	// delete does.
	deleteErr error
}

func newFakeProvider() *fakeProvider {
	return &fakeProvider{types: boatTypes, machines: map[string]provider.Machine{}, unlisted: map[string]bool{}, stopped: map[string]bool{}}
}

func (f *fakeProvider) Name() string { return "boat" }

func (f *fakeProvider) MachineTypes(context.Context) ([]provider.MachineType, error) {
	f.refreshes++
	return f.types, f.err
}

func (f *fakeProvider) Launch(ctx context.Context, spec provider.Spec) (provider.Machine, error) {
	f.mu.Lock()
	f.launches = append(f.launches, spec)
	hold := f.hold
	f.mu.Unlock()
	if hold != nil {
		select {
		case <-hold:
		case <-ctx.Done():
			return provider.Machine{}, ctx.Err()
		}
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.launchErr != nil && !f.createThenFail {
		return provider.Machine{}, f.launchErr
	}
	f.ids++
	m := provider.Machine{ID: fmt.Sprintf("bx_%d", f.ids), Name: spec.Name, Type: spec.Type, Labels: maps.Clone(spec.Labels)}
	f.machines[m.ID] = m
	return m, f.launchErr
}

func (f *fakeProvider) List(_ context.Context, labels map[string]string) ([]provider.Machine, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	out := []provider.Machine{}
	for _, m := range f.machines {
		match := !f.unlisted[m.ID]
		for k, v := range labels {
			if m.Labels[k] != v {
				match = false
			}
		}
		if match {
			out = append(out, m)
		}
	}
	return out, nil
}

func (f *fakeProvider) Alive(_ context.Context, m provider.Machine) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.aliveErr != nil {
		return false, f.aliveErr
	}
	_, exists := f.machines[m.ID]
	return exists && !f.stopped[m.ID], nil
}

func (f *fakeProvider) KeepAlive(_ context.Context, m provider.Machine, ttl time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.keptAlive = append(f.keptAlive, fmt.Sprintf("%s %s", m.ID, ttl))
	return f.keepAliveErr
}

func (f *fakeProvider) kept() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.keptAlive)
}

func (f *fakeProvider) HasName(_ context.Context, name string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, m := range f.machines {
		if m.Name == name {
			return true, nil
		}
	}
	return false, nil
}

// Delete refuses, as Boat's provider does, a machine without this
// Trireme's labels, and notes that it was asked to.
func (f *fakeProvider) Delete(_ context.Context, m provider.Machine) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	live, ok := f.machines[m.ID]
	if !ok {
		return nil
	}
	if f.deleteErr != nil {
		return f.deleteErr
	}
	if !me.Owns(live) {
		f.refusedDeletes = append(f.refusedDeletes, m.ID)
		return provider.ErrNotOwned
	}
	delete(f.machines, m.ID)
	f.deleted = append(f.deleted, m.ID)
	return nil
}

// Run notes each script as "machine: script".
func (f *fakeProvider) Run(ctx context.Context, m provider.Machine, script string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ran = append(f.ran, m.Name+": "+script)
	if f.hangScript != "" && strings.Contains(script, f.hangScript) {
		f.mu.Unlock()
		<-ctx.Done()
		f.mu.Lock()
		return []byte("still running\n"), ctx.Err()
	}
	if f.failScript != "" && strings.Contains(script, f.failScript) {
		return []byte("provisioning failed\n"), errors.New("exit status 1")
	}
	return []byte("ran " + script + "\n"), nil
}

func (f *fakeProvider) scripts() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.ran)
}

func (f *fakeProvider) Connect(ctx context.Context, m provider.Machine, port int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if port != 7743 {
		return errors.New("wrong port")
	}
	f.connected = append(f.connected, m.Name)
	if f.hangConnect {
		f.mu.Unlock()
		<-ctx.Done()
		f.mu.Lock()
		return ctx.Err()
	}
	return f.connectErr
}

func (f *fakeProvider) Disconnect(m provider.Machine) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.disconnected = append(f.disconnected, m.ID)
}

// vanish deletes a machine as someone in the provider's console would.
func (f *fakeProvider) vanish(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.machines, id)
}

func (f *fakeProvider) add(m provider.Machine) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.machines[m.ID] = m
}

func (f *fakeProvider) running() []provider.Machine {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Collect(maps.Values(f.machines))
}

func (f *fakeProvider) launched() []provider.Spec {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.launches)
}
