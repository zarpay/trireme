package pool

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/zarpay/trireme/internal/catalog"
	"github.com/zarpay/trireme/internal/config"
	"github.com/zarpay/trireme/internal/jobsystem"
	"github.com/zarpay/trireme/internal/provider"
	"github.com/zarpay/trireme/internal/state"
)

const (
	KindLaunch        = "launch"
	KindProvisioned   = "provisioned"
	KindDeleteFailed  = "delete-failed"
	KindConnectFailed = "connect-failed"

	backoffBase = time.Minute
	backoffMax  = 30 * time.Minute

	// Takt places waiting work on a new worker within a few seconds. Until
	// then the work still waits, and the machine still counts as coming, so
	// that the work gets no second machine.
	settleAfterEnlist = 30 * time.Second

	// Takt's join line and its wait for the worker take under a minute.
	defaultJoinTimeout = 5 * time.Minute
	// A provider gets a machine ready, and its forward up, in a few
	// minutes.
	defaultLaunchTimeout = 15 * time.Minute
	// The machine reaches a forward within about 30 seconds.
	connectTimeout = 2 * time.Minute

	cleanupTimeout   = 2 * time.Minute
	retryDeleteAfter = time.Minute
	nameTries        = 5
)

// incoming holds the machines on their way into the pool. Each takes one
// waiting work item that fits it.
type incoming struct {
	machines []comingMachine
	fits     func(provider.MachineType, jobsystem.Requirements) bool
}

type comingMachine struct {
	state.Machine
	size    provider.MachineType
	known   bool
	claimed bool
}

func (e *Engine) coming(ctx context.Context, now time.Time, cat catalog.Catalog) (*incoming, error) {
	records, err := e.opts.Store.Machines(ctx)
	if err != nil {
		return nil, err
	}
	in := &incoming{fits: e.fits}
	for _, r := range records {
		switch {
		case r.State == state.MachineLaunching, r.State == state.MachineProvisioning, r.State == state.MachineEnlisting:
		case r.State == state.MachineReady && now.Sub(r.UpdatedAt) < settleAfterEnlist:
		default:
			continue
		}
		cm := comingMachine{Machine: r}
		for _, t := range cat.Providers[r.Provider] {
			if t.Name == r.Type {
				cm.size, cm.known = t, true
				cm.size.Available = true
			}
		}
		in.machines = append(in.machines, cm)
	}
	return in, nil
}

// claim gives r a coming machine of the machine config key. A machine of a
// type the catalogue no longer lists fits anything, so that no work gets a
// second machine.
func (in *incoming) claim(r jobsystem.Requirements, key string) (state.Machine, bool) {
	for i := range in.machines {
		m := &in.machines[i]
		if m.claimed || m.Config != key || (m.known && !in.fits(m.size, r)) {
			continue
		}
		m.claimed = true
		return m.Machine, true
	}
	return state.Machine{}, false
}

func (e *Engine) backoffUntil(ctx context.Context, prov, typ, key string) (time.Time, error) {
	n, last, err := e.opts.Store.Streak(ctx, prov, typ, key, KindFailed, KindEnlisted)
	if err != nil || n == 0 {
		return time.Time{}, err
	}
	return last.Add(min(backoffBase<<min(n-1, 10), backoffMax)), nil
}

type nameRefusedError struct{ reason string }

func (e *nameRefusedError) Error() string { return e.reason }

// launcher starts the launches of one pass.
type launcher struct {
	engine           *Engine
	now              time.Time
	provisionTimeout time.Duration
	workers          []jobsystem.Worker
	loaded           bool
	reserved         []string
}

func (l *launcher) name(ctx context.Context, cfg config.Config, prov, typ string) (string, error) {
	e := l.engine
	p, err := e.provider(prov)
	if err != nil {
		return "", err
	}
	if !l.loaded {
		if l.workers, err = e.opts.Jobs.Workers(ctx); err != nil {
			return "", fmt.Errorf("reading workers: %w", err)
		}
		l.loaded = true
	}
	launches, err := e.opts.Store.CountEvents(ctx, KindLaunch)
	if err != nil {
		return "", err
	}
	values := nameValues{
		user:     nameSafe(e.opts.Owner.User),
		host:     nameSafe(e.opts.Owner.Host),
		provider: prov,
		typ:      typ,
		seq:      launches + len(l.reserved) + 1,
	}
	tried := []string{}
	reasons := []string{}
	for range nameTries {
		values.rand = e.opts.Rand()
		name, err := renderName(cfg.Machines.Name, values)
		if err != nil {
			return "", &nameRefusedError{reason: err.Error()}
		}
		if slices.Contains(tried, name) {
			break
		}
		tried = append(tried, name)
		if err := e.opts.Jobs.CheckName(name); err != nil {
			return "", &nameRefusedError{reason: fmt.Sprintf("machines.name %q gives %v", cfg.Machines.Name, err)}
		}
		why, err := l.taken(ctx, p, name)
		if err != nil {
			return "", err
		}
		if why == "" {
			l.reserved = append(l.reserved, name)
			return name, nil
		}
		reasons = append(reasons, name+" "+why)
	}
	return "", &nameRefusedError{reason: "refused every name machines.name gave, so that no machine loses its own: " + strings.Join(reasons, "; ")}
}

// taken says why name is not free. A name Trireme's own record launched and
// retired is free again.
func (l *launcher) taken(ctx context.Context, p provider.Provider, name string) (string, error) {
	if slices.Contains(l.reserved, name) {
		return "goes to another launch in this pass", nil
	}
	rec, ours, err := l.engine.opts.Store.MachineNamed(ctx, name)
	if err != nil {
		return "", err
	}
	if ours && rec.State != state.MachineRetired {
		return "is in the pool already", nil
	}
	if ours {
		return "", nil
	}
	if slices.ContainsFunc(l.workers, func(w jobsystem.Worker) bool { return w.Name == name }) {
		return "is a worker in the job system already", nil
	}
	exists, err := p.HasName(ctx, name)
	if err != nil {
		return "", fmt.Errorf("looking up %s at %s: %w", name, p.Name(), err)
	}
	if exists {
		return fmt.Sprintf("exists at %s already", p.Name()), nil
	}
	return "", nil
}

func (l *launcher) start(ctx context.Context, ev state.Event, machine config.Machine) error {
	e := l.engine
	rec := state.Machine{
		Name:      ev.Machine,
		Provider:  ev.Provider,
		Type:      ev.Type,
		Config:    ev.Config,
		State:     state.MachineLaunching,
		CreatedAt: l.now,
		UpdatedAt: l.now,
	}
	if err := e.opts.Store.AddMachine(ctx, rec); err != nil {
		return err
	}
	if err := e.opts.Store.Record(ctx, ev); err != nil {
		return err
	}
	machine = machine.Render(config.MachineValues{Name: rec.Name, Provider: rec.Provider, Type: rec.Type})
	e.inFlight.Add(1)
	go func() {
		defer e.inFlight.Done()
		e.launch(rec, machine, l.provisionTimeout)
	}()
	return nil
}

// launch takes a machine from launch through provisioning to enlisted. On
// any failure it deletes the machine at once.
func (e *Engine) launch(rec state.Machine, machine config.Machine, provisionTimeout time.Duration) {
	ctx := e.base
	p, err := e.provider(rec.Provider)
	if err != nil {
		e.fail(rec, provider.Machine{}, "launch", err)
		return
	}
	started := e.opts.Now()
	launchCtx, cancel := context.WithTimeout(ctx, e.opts.LaunchTimeout)
	defer cancel()
	m, err := p.Launch(launchCtx, provider.Spec{Type: rec.Type, Name: rec.Name, Image: machine.Image, Labels: e.opts.Owner.Labels()})
	if err != nil {
		e.fail(rec, m, "launch", e.overran(launchCtx, err))
		return
	}
	if err := e.opts.Store.SetMachine(ctx, rec.Name, state.MachineProvisioning, m.ID, e.opts.Now()); err != nil {
		e.fail(rec, m, "launch", err)
		return
	}
	if err := p.Connect(launchCtx, m, e.opts.Jobs.CoordinatorPort()); err != nil {
		e.fail(rec, m, "connect", e.overran(launchCtx, err))
		return
	}
	cancel()
	if err := e.provision(ctx, p, m, rec, machine.Provision, provisionTimeout); err != nil {
		e.fail(rec, m, "provision", err)
		return
	}
	if err := e.opts.Store.SetMachine(ctx, rec.Name, state.MachineEnlisting, "", e.opts.Now()); err != nil {
		e.fail(rec, m, "enlist", err)
		return
	}
	shell := func(ctx context.Context, script string) ([]byte, error) { return p.Run(ctx, m, script) }
	if err := e.enlist(ctx, rec.Name, shell); err != nil {
		e.fail(rec, m, "enlist", err)
		return
	}
	now := e.opts.Now()
	if err := e.opts.Store.SetMachine(ctx, rec.Name, state.MachineReady, "", now); err != nil {
		e.fail(rec, m, "enlist", err)
		return
	}
	e.report(ctx, state.Event{
		At: now, Kind: KindEnlisted, Machine: rec.Name, Provider: rec.Provider, Type: rec.Type, Config: rec.Config,
		Detail: fmt.Sprintf("%s (%s) joined the job system %s after its launch", rec.Name, m.ID, now.Sub(started).Round(time.Second)),
	})
}

// overran names the launch deadline when it ended the launch.
func (e *Engine) overran(ctx context.Context, err error) error {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("the launch did not finish within %s: %w", e.opts.LaunchTimeout, err)
	}
	return err
}

func (e *Engine) enlist(ctx context.Context, name string, shell jobsystem.Shell) error {
	ctx, cancel := context.WithTimeout(ctx, e.opts.JoinTimeout)
	defer cancel()
	err := e.opts.Jobs.Enlist(ctx, name, shell)
	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("the join did not finish within %s: %w", e.opts.JoinTimeout, err)
	}
	return err
}

// provision runs the provisioning script on the machine and keeps what it
// printed, so that a failed script can be read after its machine is gone.
func (e *Engine) provision(ctx context.Context, p provider.Provider, m provider.Machine, rec state.Machine, script string, timeout time.Duration) error {
	if strings.TrimSpace(script) == "" {
		return nil
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	started := e.opts.Now()
	out, runErr := p.Run(runCtx, m, script)
	if runErr != nil && errors.Is(runCtx.Err(), context.DeadlineExceeded) {
		runErr = fmt.Errorf("the script did not finish within machines.provision_timeout = %s: %w", timeout, runErr)
	}
	log := state.ProvisionLog{Machine: rec.Name, StartedAt: started, EndedAt: e.opts.Now(), Output: out}
	if runErr != nil {
		log.Error = runErr.Error()
	}
	if err := e.opts.Store.SaveProvisionLog(ctx, log); err != nil {
		return errors.Join(runErr, err)
	}
	if runErr != nil {
		return fmt.Errorf("%w; read its output with: trireme logs %s", runErr, rec.Name)
	}
	e.report(ctx, state.Event{
		At: log.EndedAt, Kind: KindProvisioned, Machine: rec.Name, Provider: rec.Provider, Type: rec.Type, Config: rec.Config,
		Detail: fmt.Sprintf("provisioned %s in %s; read its output with: trireme logs %s", rec.Name, log.EndedAt.Sub(started).Round(time.Second), rec.Name),
	})
	return nil
}

func (e *Engine) fail(rec state.Machine, m provider.Machine, stage string, cause error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(e.base), cleanupTimeout)
	defer cancel()
	e.report(ctx, state.Event{
		At: e.opts.Now(), Kind: KindFailed, Machine: rec.Name, Provider: rec.Provider, Type: rec.Type, Config: rec.Config,
		Detail: fmt.Sprintf("%s of %s failed: %v", stage, rec.Name, cause),
	})
	e.discard(ctx, rec, m, state.Event{})
}

// discard takes a machine out of the job system and deletes it, and
// records why once it goes. It is the one path that removes a worker, so
// that none cuts off a job: a worker that runs one, or gets one as its jobs
// are turned off, keeps its machine, and discard returns false. A machine
// it cannot delete stays failed, and a later pass tries again.
func (e *Engine) discard(ctx context.Context, rec state.Machine, m provider.Machine, why state.Event) bool {
	ev := state.Event{Machine: rec.Name, Provider: rec.Provider, Type: rec.Type, Config: rec.Config}
	p, err := e.provider(rec.Provider)
	if err != nil {
		e.deleteFailed(ctx, ev, rec, err)
		return true
	}
	w, enlisted, err := e.worker(ctx, rec.Name)
	if err != nil {
		e.deleteFailed(ctx, ev, rec, err)
		return true
	}
	if enlisted {
		var cancel context.CancelFunc
		var kept bool
		ctx, cancel, kept = e.turnOff(ctx, rec, w)
		defer cancel()
		if kept {
			return false
		}
		if err := e.opts.Jobs.Retire(ctx, rec.Name); err != nil {
			e.deleteFailed(ctx, ev, rec, fmt.Errorf("removing %s from the job system: %w", rec.Name, err))
			return true
		}
	}
	if why.Kind != "" {
		why.At = e.opts.Now()
		e.report(ctx, why)
	}
	if m.ID == "" {
		m.ID = rec.ProviderID
	}
	if m.ID == "" {
		found, ok, err := e.find(ctx, p, rec.Name)
		if err != nil {
			e.deleteFailed(ctx, ev, rec, err)
			return true
		}
		if !ok {
			e.retired(ctx, ev, rec.Name, fmt.Sprintf("%s never came up at %s, so there is nothing to delete", rec.Name, p.Name()))
			return true
		}
		m = found
	}
	p.Disconnect(m)
	if err := p.Delete(ctx, m); err != nil {
		rec.ProviderID = m.ID
		e.deleteFailed(ctx, ev, rec, err)
		return true
	}
	e.retired(ctx, ev, rec.Name, fmt.Sprintf("deleted %s (%s) at %s", rec.Name, m.ID, p.Name()))
	return true
}

// turnOff turns the jobs of an idle worker off, so that none lands before
// it goes, and says whether it keeps its machine: a worker that runs a job,
// or got one anyway, has its jobs turned on again and stays ready and busy.
// Once jobs may be off, the returned context outlives a stop of Trireme, so
// that a worker it drained is never left without jobs.
func (e *Engine) turnOff(ctx context.Context, rec state.Machine, w jobsystem.Worker) (context.Context, context.CancelFunc, bool) {
	onRecord := rec.State != ""
	running := w.RunningJobs
	drained := false
	var err error
	if running == 0 && onRecord {
		err = e.opts.Store.SetMachine(ctx, rec.Name, state.MachineDraining, "", e.opts.Now())
		if err != nil {
			err = fmt.Errorf("recording that it drains: %w", err)
			running = 1
		}
	}
	if running == 0 {
		running, err = e.opts.Jobs.Drain(ctx, rec.Name)
		drained = true
		if err != nil {
			err = fmt.Errorf("turning its jobs off: %w", err)
			running = 1
		}
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	if running == 0 {
		return ctx, cancel, false
	}
	now := e.opts.Now()
	ev := state.Event{At: now, Kind: KindKept, Machine: rec.Name, Provider: rec.Provider, Type: rec.Type, Config: rec.Config,
		Detail: fmt.Sprintf("%s runs a job, so it stays", rec.Name)}
	if err != nil {
		ev.Detail += fmt.Sprintf(" (%v)", err)
	}
	// A ready machine whose worker runs a job stays as it was, and that
	// repeats every pass, so only a change is acted on and recorded.
	changed := drained || rec.State != state.MachineReady
	if changed {
		if err := e.opts.Jobs.Undrain(ctx, rec.Name); err != nil {
			ev.Detail += fmt.Sprintf("; but turning its jobs on again failed: %v", err)
		}
	}
	if onRecord {
		if err := e.opts.Store.SetMachine(ctx, rec.Name, state.MachineReady, "", now); err != nil {
			ev.Detail += fmt.Sprintf("; recording that failed: %v", err)
		}
		if err := e.opts.Store.SetBusy(ctx, rec.Name, now); err != nil {
			ev.Detail += fmt.Sprintf("; recording that failed: %v", err)
		}
	}
	if changed {
		e.report(ctx, ev)
	}
	return ctx, cancel, true
}

func (e *Engine) retired(ctx context.Context, ev state.Event, name, detail string) {
	ev.At, ev.Kind, ev.Detail = e.opts.Now(), KindDeleted, detail
	if err := e.opts.Store.SetMachine(ctx, name, state.MachineRetired, "", ev.At); err != nil {
		ev.Detail += fmt.Sprintf("; but recording that failed: %v", err)
	}
	e.report(ctx, ev)
}

// deleteFailed records the machine failed. A machine failed already keeps
// the time it first failed, which abandonAfter counts from.
func (e *Engine) deleteFailed(ctx context.Context, ev state.Event, rec state.Machine, err error) {
	ev.At, ev.Kind = e.opts.Now(), KindDeleteFailed
	ev.Detail = fmt.Sprintf("could not delete %s: %v; trying again in %s", rec.Name, err, retryDeleteAfter)
	since := ev.At
	if rec.State == state.MachineFailed {
		since = rec.UpdatedAt
	}
	if setErr := e.opts.Store.SetMachine(ctx, rec.Name, state.MachineFailed, rec.ProviderID, since); setErr != nil {
		ev.Detail += fmt.Sprintf("; recording that failed too: %v", setErr)
	}
	e.report(ctx, ev)
}

// worker gives the job system's worker name, if it knows one.
func (e *Engine) worker(ctx context.Context, name string) (jobsystem.Worker, bool, error) {
	workers, err := e.opts.Jobs.Workers(ctx)
	if err != nil {
		return jobsystem.Worker{}, false, fmt.Errorf("reading workers: %w", err)
	}
	i := slices.IndexFunc(workers, func(w jobsystem.Worker) bool { return w.Name == name })
	if i < 0 {
		return jobsystem.Worker{}, false, nil
	}
	return workers[i], true, nil
}

// find looks up a machine by name among those that carry this Trireme's
// labels, for a launch that ended before the provider named its id.
func (e *Engine) find(ctx context.Context, p provider.Provider, name string) (provider.Machine, bool, error) {
	owned, err := e.owned(ctx, p)
	if err != nil {
		return provider.Machine{}, false, err
	}
	for _, m := range owned {
		if m.Name == name {
			return m, true, nil
		}
	}
	return provider.Machine{}, false, nil
}

// deleteFailedMachines tries again to delete machines whose deletion
// failed, and gives up those that failed for abandonAfter.
func (e *Engine) deleteFailedMachines(ctx context.Context, now time.Time) error {
	records, err := e.opts.Store.Machines(ctx)
	if err != nil {
		return err
	}
	failed := map[string]bool{}
	for _, r := range records {
		if r.State != state.MachineFailed {
			continue
		}
		failed[r.Name] = true
		if now.Sub(r.UpdatedAt) >= abandonAfter {
			e.abandon(ctx, now, r, fmt.Sprintf("%s could not be deleted for %s", r.Name, now.Sub(r.UpdatedAt).Round(time.Minute)))
			continue
		}
		if now.Sub(r.UpdatedAt) < retryDeleteAfter || now.Sub(e.deleteTried[r.Name]) < retryDeleteAfter {
			continue
		}
		e.deleteTried[r.Name] = now
		e.discard(ctx, r, provider.Machine{ID: r.ProviderID, Name: r.Name}, state.Event{})
	}
	maps.DeleteFunc(e.deleteTried, func(name string, _ time.Time) bool { return !failed[name] })
	return nil
}

// resume takes up the machines of an earlier run. Its forwards ended with
// it, so ready machines connect again. A launch it left half done cannot go
// on, so that machine goes. A machine it left enlisting or draining may run
// a job, so it goes only if it runs none.
func (e *Engine) resume(ctx context.Context) error {
	records, err := e.opts.Store.Machines(ctx)
	if err != nil {
		return err
	}
	for _, r := range records {
		m := provider.Machine{ID: r.ProviderID, Name: r.Name, Type: r.Type}
		left := state.Event{Kind: KindDeleted, Machine: r.Name, Provider: r.Provider, Type: r.Type, Config: r.Config,
			Detail: fmt.Sprintf("%s was %s when Trireme last stopped", r.Name, r.State)}
		switch r.State {
		case state.MachineLaunching, state.MachineProvisioning:
			e.discard(ctx, r, m, left)
		case state.MachineEnlisting, state.MachineDraining:
			left.Detail += ", and runs no job"
			if !e.discard(ctx, r, m, left) {
				e.connectAgain(ctx, r, m)
			}
		case state.MachineReady:
			e.connectAgain(ctx, r, m)
		}
	}
	return nil
}

// connectAgain starts the forward of a machine an earlier run left. A
// machine it cannot reach yet, as on a boot without network, stays: the
// offline path retires it if it stays offline and runs no job.
func (e *Engine) connectAgain(ctx context.Context, r state.Machine, m provider.Machine) {
	p, err := e.provider(r.Provider)
	if err == nil {
		err = e.connect(p, m)
	}
	if err != nil {
		e.report(ctx, state.Event{At: e.opts.Now(), Kind: KindConnectFailed, Machine: r.Name, Provider: r.Provider, Type: r.Type, Config: r.Config,
			Detail: fmt.Sprintf("connecting %s again failed: %v; it stays", r.Name, err)})
		return
	}
	e.reconnected[r.Name] = e.opts.Now()
}

func (e *Engine) provider(name string) (provider.Provider, error) {
	for _, p := range e.opts.Providers {
		if p.Name() == name {
			return p, nil
		}
	}
	return nil, fmt.Errorf("no provider %s is configured", name)
}

// connect starts the forward of a machine that runs already. Its wait for
// the machine to reach the coordinator is bounded, so that a hung probe
// does not hold up the pass; the forward itself lasts until Disconnect.
func (e *Engine) connect(p provider.Provider, m provider.Machine) error {
	ctx, cancel := context.WithTimeout(e.base, connectTimeout)
	defer cancel()
	return p.Connect(ctx, m, e.opts.Jobs.CoordinatorPort())
}

// report records an event that no pass returns, and hands it to Notify.
func (e *Engine) report(ctx context.Context, ev state.Event) {
	if err := e.opts.Store.Record(ctx, ev); err != nil {
		ev.Detail += fmt.Sprintf(" (not recorded: %v)", err)
	}
	if e.opts.Notify != nil {
		e.opts.Notify(ev)
	}
}
