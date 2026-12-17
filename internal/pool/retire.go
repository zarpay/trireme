package pool

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/zarpay/trireme/internal/config"
	"github.com/zarpay/trireme/internal/jobsystem"
	"github.com/zarpay/trireme/internal/provider"
	"github.com/zarpay/trireme/internal/state"
)

const (
	KindRetire          = "retire"
	KindKept            = "kept"
	KindVanished        = "vanished"
	KindRemoved         = "removed"
	KindLost            = "lost"
	KindReconnect       = "reconnect"
	KindOffline         = "offline"
	KindKeepAliveFailed = "keep-alive-failed"

	// The provider's forward restarts itself within about a minute of its
	// tunnel dying, so a worker offline for longer needs more than that.
	offlineAfter = 2 * time.Minute

	// The provider stops a live machine at its TTL only once Trireme has
	// not renewed it for this long, so a pass that stalls for a while does
	// not stop a machine mid-job.
	keepAliveFloor = 2 * time.Hour
	keepAliveEvery = 5 * time.Minute
)

// reconcile compares the records with the provider and the job system,
// takes up what changed outside Trireme, and retires idle machines.
func (e *Engine) reconcile(ctx context.Context, now time.Time, cfg config.Config) error {
	// Records come first: a launch records its machine before the provider
	// and the job system know it, so neither can look lost or removed.
	records, err := e.opts.Store.Machines(ctx)
	if err != nil {
		return err
	}
	onRecord := map[string]bool{}
	for _, r := range records {
		onRecord[r.Name] = true
	}

	type lostMachine struct {
		p provider.Provider
		m provider.Machine
	}
	lost := []lostMachine{}
	atProvider := map[string]map[string]provider.Machine{}
	for _, p := range e.opts.Providers {
		listed, err := p.List(ctx, e.opts.Owner.Labels())
		if err != nil {
			return fmt.Errorf("listing machines at %s: %w", p.Name(), err)
		}
		byID := map[string]provider.Machine{}
		for _, m := range listed {
			if !e.opts.Owner.Owns(m) {
				continue
			}
			byID[m.ID] = m
			if !onRecord[m.Name] {
				lost = append(lost, lostMachine{p, m})
			}
		}
		atProvider[p.Name()] = byID
	}
	workers, err := e.opts.Jobs.Workers(ctx)
	if err != nil {
		return fmt.Errorf("reading workers: %w", err)
	}
	inJobs := map[string]jobsystem.Worker{}
	for _, w := range workers {
		inJobs[w.Name] = w
	}
	for _, l := range lost {
		e.retireLost(ctx, l.p, l.m)
	}

	idle := []state.Machine{}
	for _, r := range records {
		live, known := atProvider[r.Provider]
		if !known || r.State != state.MachineReady {
			continue
		}
		m, exists := live[r.ProviderID]
		w, enlisted := inJobs[r.Name]
		switch {
		case !exists:
			e.vanished(ctx, r)
		case !enlisted:
			e.discard(ctx, r, m, state.Event{Kind: KindRemoved, Machine: r.Name, Provider: r.Provider, Type: r.Type,
				Detail: fmt.Sprintf("%s is no longer a worker in the job system, so it goes", r.Name)})
		case !w.Online:
			e.offline(ctx, now, r, m, w)
		default:
			delete(e.reconnected, r.Name)
			busy := r.BusyAt
			if w.RunningJobs > 0 {
				busy = now
			} else if w.LastJobEnded.After(busy) {
				busy = w.LastJobEnded
			}
			if !busy.Equal(r.BusyAt) {
				if err := e.opts.Store.SetBusy(ctx, r.Name, busy); err != nil {
					return err
				}
				r.BusyAt = busy
			}
			if w.RunningJobs == 0 && now.Sub(r.IdleSince()) >= cfg.Machines.RetireIdleAfter {
				idle = append(idle, r)
			}
		}
	}
	return e.retireIdle(ctx, now, cfg, idle)
}

// retireIdle retires the longest idle machines first, and keeps
// machines.min up.
func (e *Engine) retireIdle(ctx context.Context, now time.Time, cfg config.Config, idle []state.Machine) error {
	up, err := e.opts.Store.PoolSize(ctx)
	if err != nil {
		return err
	}
	slices.SortStableFunc(idle, func(a, b state.Machine) int { return a.IdleSince().Compare(b.IdleSince()) })
	for _, r := range idle {
		if up <= cfg.Machines.Min {
			return nil
		}
		why := state.Event{Kind: KindRetire, Machine: r.Name, Provider: r.Provider, Type: r.Type,
			Detail: fmt.Sprintf("%s was idle for %s (machines.retire_idle_after = %s); drained it", r.Name, now.Sub(r.IdleSince()).Round(time.Second), cfg.Machines.RetireIdleAfter)}
		if e.discard(ctx, r, provider.Machine{ID: r.ProviderID, Name: r.Name, Type: r.Type}, why) {
			up--
		}
	}
	return nil
}

// vanished takes up a machine that the provider's listing missed, as one
// deleted by hand or stopped at its TTL. A listing can miss a machine that
// runs, so only the provider's answer by id drops it.
func (e *Engine) vanished(ctx context.Context, r state.Machine) {
	p, err := e.provider(r.Provider)
	if err != nil {
		return
	}
	m := provider.Machine{ID: r.ProviderID, Name: r.Name, Type: r.Type}
	alive, err := p.Alive(ctx, m)
	if err != nil || alive {
		return
	}
	why := state.Event{Kind: KindVanished, Machine: r.Name, Provider: r.Provider, Type: r.Type,
		Detail: fmt.Sprintf("%s (%s) is gone or stopped at %s", r.Name, r.ProviderID, r.Provider)}
	if e.discard(ctx, r, m, why) {
		delete(e.reconnected, r.Name)
	}
}

// KeepAlive moves the provider's stop of each live machine ahead. It needs
// no job system and no config, so that neither, broken, lets the provider
// stop a machine that may run a job.
func (e *Engine) KeepAlive(ctx context.Context) error {
	if e.opts.DryRun {
		return nil
	}
	e.resolveBase()
	return e.keepAlive(ctx, e.opts.Now())
}

// keepAlive moves the provider's stop of each machine that may run ahead,
// at most every keepAliveEvery. It asks the provider for the machine by the
// listing, and by the id on record when the listing fails.
func (e *Engine) keepAlive(ctx context.Context, now time.Time) error {
	records, err := e.opts.Store.Machines(ctx)
	if err != nil {
		return err
	}
	ttl := max(2*e.lastGood.Machines.RetireIdleAfter, keepAliveFloor)
	live := map[string]bool{}
	due := map[string][]state.Machine{}
	for _, r := range records {
		if r.ProviderID == "" || !slices.Contains([]string{state.MachineReady, state.MachineDraining, state.MachineFailed}, r.State) {
			continue
		}
		live[r.Name] = true
		if last, ok := e.keptAlive[r.Name]; ok && now.Sub(last) < keepAliveEvery {
			continue
		}
		due[r.Provider] = append(due[r.Provider], r)
	}
	maps.DeleteFunc(e.keptAlive, func(name string, _ time.Time) bool { return !live[name] })
	for name, rs := range due {
		p, err := e.provider(name)
		if err != nil {
			continue
		}
		listed, listErr := p.List(ctx, e.opts.Owner.Labels())
		byID := map[string]provider.Machine{}
		for _, m := range listed {
			if e.opts.Owner.Owns(m) {
				byID[m.ID] = m
			}
		}
		for _, r := range rs {
			m, ok := byID[r.ProviderID]
			if !ok && listErr == nil {
				continue
			}
			if !ok {
				m = provider.Machine{ID: r.ProviderID, Name: r.Name, Type: r.Type}
			}
			e.keptAlive[r.Name] = now
			if err := p.KeepAlive(ctx, m, ttl); err != nil {
				e.report(ctx, state.Event{At: now, Kind: KindKeepAliveFailed, Machine: r.Name, Provider: r.Provider, Type: r.Type,
					Detail: fmt.Sprintf("%v; trying again in %s", err, keepAliveEvery)})
			}
		}
	}
	return nil
}

// offline restarts the forward of a worker the job system lost, and
// retires the machine if that does not bring it back.
func (e *Engine) offline(ctx context.Context, now time.Time, r state.Machine, m provider.Machine, w jobsystem.Worker) {
	since := w.OfflineSince
	if since.IsZero() {
		since = now
	}
	restarted, ok := e.reconnected[r.Name]
	if ok && restarted.After(since) {
		since = restarted
	}
	if now.Sub(since) < offlineAfter {
		return
	}
	ev := state.Event{At: now, Machine: r.Name, Provider: r.Provider, Type: r.Type}
	if !ok {
		ev.Kind, ev.Detail = KindReconnect, fmt.Sprintf("%s has been offline in the job system for %s; restarting its forward", r.Name, now.Sub(since).Round(time.Second))
		e.report(ctx, ev)
		p, err := e.provider(r.Provider)
		if err == nil {
			p.Disconnect(m)
			err = e.connect(p, m)
		}
		e.reconnected[r.Name] = e.opts.Now()
		if err == nil {
			return
		}
		ev.Detail = fmt.Sprintf("restarting the forward of %s failed: %v", r.Name, err)
	} else {
		ev.Detail = fmt.Sprintf("%s is still offline %s after its forward was restarted", r.Name, now.Sub(restarted).Round(time.Second))
	}
	ev.Kind = KindOffline
	if e.discard(ctx, r, m, ev) {
		delete(e.reconnected, r.Name)
	}
}

// retireLost retires a machine with this Trireme's labels that it has no
// record of, as after a crash that lost its records. Trireme would not
// know its config or whether it ever joined, and a new machine for waiting
// work takes about a minute, so it is retired rather than taken up.
func (e *Engine) retireLost(ctx context.Context, p provider.Provider, m provider.Machine) {
	why := state.Event{Kind: KindLost, Machine: m.Name, Provider: p.Name(), Type: m.Type,
		Detail: fmt.Sprintf("%s (%s) carries this Trireme's labels but has no record", m.Name, m.ID)}
	e.discard(ctx, state.Machine{Name: m.Name, Provider: p.Name(), Type: m.Type, ProviderID: m.ID}, m, why)
}
