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

var taktRules = &takt.Adapter{}

type fakeJobs struct {
	work []jobsystem.Work

	mu           sync.Mutex
	workers      []jobsystem.Worker
	workersErr   error
	afterWorkers func()
	enlistErr    error
	joinThenFail bool
	joinRunning  int
	landing      int
	drainErr     error
	onDrain      func()
	enlisted     []string
	drained      []string
	undrained    []string
	retired      []string
}

func (f *fakeJobs) Work(context.Context) ([]jobsystem.Work, error) { return f.work, nil }

func (f *fakeJobs) Workers(ctx context.Context) ([]jobsystem.Worker, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f.mu.Lock()
	workers, err, after := slices.Clone(f.workers), f.workersErr, f.afterWorkers
	f.afterWorkers = nil
	f.mu.Unlock()
	if err != nil {
		return nil, err
	}
	if after != nil {
		after()
	}
	return workers, nil
}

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

func (f *fakeJobs) Drain(ctx context.Context, name string) (int, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	f.mu.Lock()
	f.drained = append(f.drained, name)
	landing, drainErr, onDrain := f.landing, f.drainErr, f.onDrain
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

func (f *fakeJobs) set(name string, change func(*jobsystem.Worker)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := range f.workers {
		if f.workers[i].Name == name {
			change(&f.workers[i])
		}
	}
}

func (f *fakeJobs) worker(name string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.ContainsFunc(f.workers, func(w jobsystem.Worker) bool { return w.Name == name })
}

type fakeProvider struct {
	typesErr  error
	refreshes int

	mu             sync.Mutex
	machines       map[string]provider.Machine
	unlisted       map[string]bool
	stopped        map[string]bool
	ids            int
	hold           chan struct{}
	hang           string
	launchErr      error
	createThenFail bool
	lostID         bool
	failScript     string
	connectErr     error
	listErr        error
	aliveErr       error
	keepAliveErr   error
	deleteErr      error
	launches       []provider.Spec
	ran            []string
	connected      []string
	keptAlive      []string
	deleted        []string
	refusedDeletes []string
}

func newFakeProvider() *fakeProvider {
	return &fakeProvider{machines: map[string]provider.Machine{}, unlisted: map[string]bool{}, stopped: map[string]bool{}}
}

func (f *fakeProvider) Name() string { return "boat" }

func (f *fakeProvider) MachineTypes(context.Context) ([]provider.MachineType, error) {
	f.refreshes++
	return boatTypes, f.typesErr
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
	if f.lostID {
		return provider.Machine{}, f.launchErr
	}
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
			match = match && m.Labels[k] == v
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
	_, exists := f.machines[m.ID]
	return exists && !f.stopped[m.ID], f.aliveErr
}

func (f *fakeProvider) KeepAlive(_ context.Context, m provider.Machine, ttl time.Duration) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.keptAlive = append(f.keptAlive, fmt.Sprintf("%s %s", m.ID, ttl))
	return f.keepAliveErr
}

func (f *fakeProvider) HasName(_ context.Context, name string) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.ContainsFunc(slices.Collect(maps.Values(f.machines)), func(m provider.Machine) bool { return m.Name == name }), nil
}

func (f *fakeProvider) Delete(_ context.Context, m provider.Machine) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	live, ok := f.machines[m.ID]
	switch {
	case !ok:
		return nil
	case f.deleteErr != nil:
		return f.deleteErr
	case !me.Owns(live):
		f.refusedDeletes = append(f.refusedDeletes, m.ID)
		return provider.ErrNotOwned
	}
	delete(f.machines, m.ID)
	f.deleted = append(f.deleted, m.ID)
	return nil
}

func (f *fakeProvider) Run(ctx context.Context, m provider.Machine, script string) ([]byte, error) {
	f.mu.Lock()
	f.ran = append(f.ran, m.Name+": "+script)
	hang, fail := f.hang != "" && strings.Contains(script, f.hang), f.failScript != "" && strings.Contains(script, f.failScript)
	f.mu.Unlock()
	switch {
	case hang:
		<-ctx.Done()
		return []byte("still running\n"), ctx.Err()
	case fail:
		return []byte("provisioning failed\n"), errors.New("exit status 1")
	}
	return []byte("ran " + script + "\n"), nil
}

func (f *fakeProvider) Connect(ctx context.Context, m provider.Machine, port int) error {
	f.mu.Lock()
	f.connected = append(f.connected, m.Name)
	hang, err := f.hang == "connect", f.connectErr
	f.mu.Unlock()
	if port != 7743 {
		return errors.New("wrong port")
	}
	if hang {
		<-ctx.Done()
		return ctx.Err()
	}
	return err
}

func (f *fakeProvider) Disconnect(provider.Machine) {}

func (f *fakeProvider) add(m provider.Machine) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.machines[m.ID] = m
}

func (f *fakeProvider) vanish(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.machines, id)
}

func (f *fakeProvider) kept() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.keptAlive)
}

func (f *fakeProvider) launched() []provider.Spec {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.launches)
}
