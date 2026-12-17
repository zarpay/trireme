package pool

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/zarpay/trireme/internal/jobsystem"
	"github.com/zarpay/trireme/internal/provider"
	"github.com/zarpay/trireme/internal/state"
)

const (
	// Boat's forward restarts itself within about a minute of its tunnel dying.
	offlineAfter      = 2 * time.Minute
	retryOfflineAfter = 15 * time.Minute
	retryDeleteAfter  = time.Minute

	keepAliveFloor = 2 * time.Hour
	keepAliveEvery = 5 * time.Minute

	// A Takt worker exits 3 minutes after it loses the coordinator, so one offline this long runs nothing.
	abandonAfter = 24 * time.Hour
)

func (e *Engine) tend(ctx context.Context, now time.Time) error {
	// Read before the listings: a launch records its machine before the provider knows it.
	records, err := e.opts.Store.Machines(ctx)
	if err != nil {
		return err
	}
	onRecord := map[string]bool{}
	for _, r := range records {
		onRecord[r.Name] = true
	}
	stale := func(name string, _ time.Time) bool { return !onRecord[name] }
	maps.DeleteFunc(e.keptAlive, stale)
	maps.DeleteFunc(e.reconnected, stale)

	e.keepAlive(ctx, now, records)
	e.retryDeletes(ctx, now, records)
	if !e.hasGood {
		return nil
	}
	return e.reconcile(ctx, now, records, onRecord)
}

func (e *Engine) keepAlive(ctx context.Context, now time.Time, records []state.Machine) {
	ttl := max(2*e.lastGood.Machines.RetireIdleAfter, keepAliveFloor)
	for _, r := range records {
		p, ok := e.providers[r.Provider]
		live := r.State == state.MachineReady || r.State == state.MachineDraining || r.State == state.MachineFailed
		if !ok || !live || r.ProviderID == "" || now.Sub(e.keptAlive[r.Name]) < keepAliveEvery {
			continue
		}
		if r.State == state.MachineFailed && (now.Sub(r.FailedAt) >= abandonAfter || !e.mayRunJob(ctx, r.Name)) {
			continue
		}
		e.keptAlive[r.Name] = now
		if err := p.KeepAlive(ctx, machineOf(r), ttl); err != nil {
			e.report(ctx, r, KindKeepAliveFailed, fmt.Sprintf("%v; trying again in %s", err, keepAliveEvery))
		}
	}
}

func (e *Engine) mayRunJob(ctx context.Context, name string) bool {
	workers, err := e.opts.Jobs.Workers(ctx)
	if err != nil {
		return true
	}
	return slices.ContainsFunc(workers, func(w jobsystem.Worker) bool { return w.Name == name && w.RunningJobs > 0 })
}

func (e *Engine) retryDeletes(ctx context.Context, now time.Time, records []state.Machine) {
	for _, r := range records {
		switch {
		case r.State != state.MachineFailed:
		case now.Sub(r.FailedAt) >= abandonAfter:
			e.abandon(ctx, r, fmt.Sprintf("%s could not be deleted for %s", r.Name, now.Sub(r.FailedAt).Round(time.Minute)))
		case now.Sub(r.UpdatedAt) >= retryDeleteAfter:
			e.discard(ctx, r, "", "")
		}
	}
}

func (e *Engine) reconcile(ctx context.Context, now time.Time, records []state.Machine, onRecord map[string]bool) error {
	workers, err := e.opts.Jobs.Workers(ctx)
	if err != nil {
		return fmt.Errorf("reading workers: %w", err)
	}
	inJobs := map[string]jobsystem.Worker{}
	for _, w := range workers {
		inJobs[w.Name] = w
	}
	listed := map[string]map[string]provider.Machine{}
	for _, p := range e.opts.Providers {
		byID, err := e.owned(ctx, p)
		if err != nil {
			return err
		}
		for _, m := range byID {
			if !onRecord[m.Name] {
				lost := state.Machine{Name: m.Name, Provider: p.Name(), Type: m.Type, ProviderID: m.ID}
				e.discard(ctx, lost, KindLost, fmt.Sprintf("%s (%s) carries this Trireme's labels but has no record", m.Name, m.ID))
			}
		}
		listed[p.Name()] = byID
	}

	machines := e.lastGood.Machines
	idle := []state.Machine{}
	for _, r := range records {
		byID, ok := listed[r.Provider]
		if !ok {
			continue
		}
		if r.State == state.MachineAbandoned && e.gone(ctx, r) {
			e.retired(ctx, r, fmt.Sprintf("%s (%s), which Trireme gave up, is gone at %s", r.Name, r.ProviderID, r.Provider))
		}
		if r.State != state.MachineReady {
			continue
		}
		w, enlisted := inJobs[r.Name]
		_, exists := byID[r.ProviderID]
		switch {
		case !exists:
			if e.gone(ctx, r) {
				e.discard(ctx, r, KindVanished, fmt.Sprintf("%s (%s) is gone or stopped at %s", r.Name, r.ProviderID, r.Provider))
			}
		case !enlisted:
			e.discard(ctx, r, KindRemoved, fmt.Sprintf("%s is no longer a worker in the job system, so it goes", r.Name))
		case !w.Online:
			e.offline(ctx, now, r, w)
		case w.RunningJobs > 0:
			delete(e.reconnected, r.Name)
			if err := e.opts.Store.SetBusy(ctx, r.Name, now); err != nil {
				return err
			}
		default:
			delete(e.reconnected, r.Name)
			if w.LastJobEnded.After(r.BusyAt) {
				if err := e.opts.Store.SetBusy(ctx, r.Name, w.LastJobEnded); err != nil {
					return err
				}
				r.BusyAt = w.LastJobEnded
			}
			if now.Sub(r.IdleSince()) >= machines.RetireIdleAfter {
				idle = append(idle, r)
			}
		}
	}

	up, err := e.opts.Store.PoolSize(ctx)
	if err != nil {
		return err
	}
	slices.SortStableFunc(idle, func(a, b state.Machine) int { return a.IdleSince().Compare(b.IdleSince()) })
	for _, r := range idle {
		if up <= machines.Min {
			break
		}
		detail := fmt.Sprintf("%s was idle for %s (machines.retire_idle_after = %s); drained it",
			r.Name, now.Sub(r.IdleSince()).Round(time.Second), machines.RetireIdleAfter)
		if !e.discard(ctx, r, KindRetire, detail) {
			up--
		}
	}
	return nil
}

func (e *Engine) offline(ctx context.Context, now time.Time, r state.Machine, w jobsystem.Worker) {
	if now.Sub(w.OfflineSince) >= abandonAfter {
		e.abandon(ctx, r, fmt.Sprintf("%s has been offline in the job system for %s", r.Name, now.Sub(w.OfflineSince).Round(time.Minute)))
		return
	}
	restarted, ok := e.reconnected[r.Name]
	since := w.OfflineSince
	if restarted.After(since) {
		since = restarted
	}
	if now.Sub(since) < offlineAfter {
		return
	}
	if ok {
		if now.Sub(r.BusyAt) >= retryOfflineAfter {
			e.discard(ctx, r, KindOffline, fmt.Sprintf("%s is still offline %s after its forward was restarted",
				r.Name, now.Sub(restarted).Round(time.Second)))
		}
		return
	}
	e.report(ctx, r, KindReconnect, fmt.Sprintf("%s has been offline in the job system for %s; restarting its forward",
		r.Name, now.Sub(since).Round(time.Second)))
	p := e.providers[r.Provider]
	p.Disconnect(machineOf(r))
	err := e.connect(ctx, p, machineOf(r))
	e.reconnected[r.Name] = e.opts.Now()
	if err != nil {
		e.discard(ctx, r, KindOffline, fmt.Sprintf("restarting the forward of %s failed: %v", r.Name, err))
	}
}

func (e *Engine) abandon(ctx context.Context, r state.Machine, why string) {
	detail := fmt.Sprintf("%s, so Trireme gives it up: %s stops it at its TTL. Check it, and delete it by hand", why, r.Provider)
	if err := e.opts.Store.SetMachine(ctx, r.Name, state.MachineAbandoned, "", e.opts.Now()); err != nil {
		detail += fmt.Sprintf("; but recording that failed: %v", err)
	}
	if p, ok := e.providers[r.Provider]; ok {
		p.Disconnect(machineOf(r))
	}
	e.report(ctx, r, KindAbandoned, detail)
}

func (e *Engine) gone(ctx context.Context, r state.Machine) bool {
	alive, err := e.providers[r.Provider].Alive(ctx, machineOf(r))
	return err == nil && !alive
}

func (e *Engine) discard(ctx context.Context, r state.Machine, kind, detail string) (kept bool) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupTimeout)
	defer cancel()
	p, ok := e.providers[r.Provider]
	if !ok {
		e.deleteFailed(ctx, r, fmt.Errorf("no provider %s is configured", r.Provider))
		return false
	}
	workers, err := e.opts.Jobs.Workers(ctx)
	if err != nil {
		e.deleteFailed(ctx, r, fmt.Errorf("reading workers: %w", err))
		return false
	}
	if i := slices.IndexFunc(workers, func(w jobsystem.Worker) bool { return w.Name == r.Name }); i >= 0 {
		if e.keep(ctx, r, workers[i].RunningJobs) {
			return true
		}
		if err := e.opts.Jobs.Retire(ctx, r.Name); err != nil {
			e.deleteFailed(ctx, r, fmt.Errorf("removing %s from the job system: %w", r.Name, err))
			return false
		}
	}
	if kind != "" {
		e.report(ctx, r, kind, detail)
	}
	if r.ProviderID == "" {
		owned, err := e.owned(ctx, p)
		if err != nil {
			e.deleteFailed(ctx, r, err)
			return false
		}
		for _, m := range owned {
			if m.Name == r.Name {
				r.ProviderID = m.ID
			}
		}
		if r.ProviderID == "" {
			e.retired(ctx, r, fmt.Sprintf("%s never came up at %s, so there is nothing to delete", r.Name, r.Provider))
			return false
		}
	}
	p.Disconnect(machineOf(r))
	if err := p.Delete(ctx, machineOf(r)); err != nil {
		e.deleteFailed(ctx, r, err)
		return false
	}
	e.retired(ctx, r, fmt.Sprintf("deleted %s (%s) at %s", r.Name, r.ProviderID, r.Provider))
	return false
}

func (e *Engine) keep(ctx context.Context, r state.Machine, running int) bool {
	drained := false
	var err error
	if running == 0 {
		if err = e.opts.Store.SetMachine(ctx, r.Name, state.MachineDraining, "", e.opts.Now()); err == nil {
			drained = true
			running, err = e.opts.Jobs.Drain(ctx, r.Name)
		}
		if running == 0 && err == nil {
			return false
		}
	}
	detail := fmt.Sprintf("%s runs a job, so it stays", r.Name)
	if err != nil {
		detail += fmt.Sprintf(" (%v)", err)
	}
	changed := drained || r.State != state.MachineReady
	if changed {
		if err := e.opts.Jobs.Undrain(ctx, r.Name); err != nil {
			detail += fmt.Sprintf("; but turning its jobs on again failed: %v", err)
		}
	}
	now := e.opts.Now()
	if err := errors.Join(
		e.opts.Store.SetMachine(ctx, r.Name, state.MachineReady, "", now),
		e.opts.Store.SetBusy(ctx, r.Name, now),
	); err != nil {
		detail += fmt.Sprintf("; recording that failed: %v", err)
	}
	if changed {
		e.report(ctx, r, KindKept, detail)
	}
	return true
}

func (e *Engine) retired(ctx context.Context, r state.Machine, detail string) {
	if err := e.opts.Store.SetMachine(ctx, r.Name, state.MachineRetired, "", e.opts.Now()); err != nil {
		detail += fmt.Sprintf("; but recording that failed: %v", err)
	}
	e.report(ctx, r, KindDeleted, detail)
}

func (e *Engine) deleteFailed(ctx context.Context, r state.Machine, err error) {
	detail := fmt.Sprintf("could not delete %s: %v; trying again in %s", r.Name, err, retryDeleteAfter)
	if err := e.opts.Store.SetMachine(ctx, r.Name, state.MachineFailed, r.ProviderID, e.opts.Now()); err != nil {
		detail += fmt.Sprintf("; recording that failed too: %v", err)
	}
	e.report(ctx, r, KindDeleteFailed, detail)
}

func (e *Engine) resume(ctx context.Context) error {
	records, err := e.opts.Store.Machines(ctx)
	if err != nil {
		return err
	}
	for _, r := range records {
		switch r.State {
		case state.MachineLaunching, state.MachineProvisioning, state.MachineEnlisting, state.MachineDraining:
			if e.discard(ctx, r, KindDeleted, fmt.Sprintf("%s was %s when Trireme last stopped", r.Name, r.State)) {
				e.connectAgain(ctx, r)
			}
		case state.MachineReady:
			e.connectAgain(ctx, r)
		}
	}
	return nil
}

func (e *Engine) connectAgain(ctx context.Context, r state.Machine) {
	p, ok := e.providers[r.Provider]
	err := fmt.Errorf("no provider %s is configured", r.Provider)
	if ok {
		err = e.connect(ctx, p, machineOf(r))
	}
	if err != nil {
		e.report(ctx, r, KindConnectFailed, fmt.Sprintf("connecting %s again failed: %v; it stays", r.Name, err))
		return
	}
	e.reconnected[r.Name] = e.opts.Now()
}

func (e *Engine) connect(ctx context.Context, p provider.Provider, m provider.Machine) error {
	ctx, cancel := context.WithTimeout(ctx, connectTimeout)
	defer cancel()
	return p.Connect(ctx, m, e.opts.Jobs.CoordinatorPort())
}

func (e *Engine) owned(ctx context.Context, p provider.Provider) (map[string]provider.Machine, error) {
	listed, err := p.List(ctx, e.opts.Owner.Labels())
	if err != nil {
		return nil, fmt.Errorf("listing machines at %s: %w", p.Name(), err)
	}
	byID := map[string]provider.Machine{}
	for _, m := range listed {
		if e.opts.Owner.Owns(m) {
			byID[m.ID] = m
		}
	}
	return byID, nil
}

func machineOf(r state.Machine) provider.Machine {
	return provider.Machine{ID: r.ProviderID, Name: r.Name, Type: r.Type}
}
