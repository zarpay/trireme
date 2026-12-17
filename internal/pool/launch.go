package pool

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/zarpay/trireme/internal/config"
	"github.com/zarpay/trireme/internal/jobsystem"
	"github.com/zarpay/trireme/internal/provider"
	"github.com/zarpay/trireme/internal/state"
)

const (
	backoffBase = time.Minute
	backoffMax  = 30 * time.Minute

	// Takt places waiting work on a new worker within a few seconds.
	settleAfterEnlist = 30 * time.Second

	connectTimeout = 2 * time.Minute
	cleanupTimeout = 2 * time.Minute
)

func (p *planner) comingMachines(ctx context.Context) ([]state.Machine, error) {
	records, err := p.opts.Store.Machines(ctx)
	if err != nil {
		return nil, err
	}
	coming := []state.Machine{}
	for _, r := range records {
		switch r.State {
		case state.MachineLaunching, state.MachineProvisioning, state.MachineEnlisting:
			coming = append(coming, r)
		case state.MachineReady:
			if p.now.Sub(r.UpdatedAt) < settleAfterEnlist {
				coming = append(coming, r)
			}
		}
	}
	return coming, nil
}

func (p *planner) claim(r jobsystem.Requirements, key string) (state.Machine, bool) {
	for i, m := range p.coming {
		if m.Config != key {
			continue
		}
		types := p.cat.Providers[m.Provider]
		j := slices.IndexFunc(types, func(t provider.MachineType) bool { return t.Name == m.Type })
		if j >= 0 && !p.fits(types[j], r) {
			continue
		}
		p.coming = slices.Delete(p.coming, i, i+1)
		return m, true
	}
	return state.Machine{}, false
}

func (e *Engine) backoffUntil(ctx context.Context, ev state.Event) (time.Time, error) {
	n, last, err := e.opts.Store.Streak(ctx, ev.Provider, ev.Type, ev.Config, KindFailed, KindEnlisted)
	if err != nil || n == 0 {
		return time.Time{}, err
	}
	return last.Add(min(backoffBase<<min(n-1, 10), backoffMax)), nil
}

func (e *Engine) start(ctx context.Context, p provider.Provider, ev state.Event, cfg config.Config) error {
	rec := state.Machine{
		Name:      ev.Machine,
		Provider:  ev.Provider,
		Type:      ev.Type,
		Config:    ev.Config,
		State:     state.MachineLaunching,
		CreatedAt: ev.At,
		UpdatedAt: ev.At,
	}
	if err := e.opts.Store.AddMachine(ctx, rec); err != nil {
		return err
	}
	if err := e.opts.Store.Record(ctx, ev); err != nil {
		return err
	}
	machine, _ := cfg.Machine(rec.Provider)
	machine = machine.Render(config.MachineValues{Name: rec.Name, Provider: rec.Provider, Type: rec.Type})
	e.inFlight.Add(1)
	go func() {
		defer e.inFlight.Done()
		e.launch(ctx, p, rec, machine, cfg.Machines.ProvisionTimeout)
	}()
	return nil
}

func (e *Engine) launch(ctx context.Context, p provider.Provider, rec state.Machine, machine config.Machine, provisionTimeout time.Duration) {
	started := e.opts.Now()
	if err := e.bringUp(ctx, p, &rec, machine, provisionTimeout); err != nil {
		ctx := context.WithoutCancel(ctx)
		e.report(ctx, rec, KindFailed, err.Error())
		e.discard(ctx, rec, "", "")
		return
	}
	e.report(ctx, rec, KindEnlisted, fmt.Sprintf("%s (%s) joined the job system %s after its launch",
		rec.Name, rec.ProviderID, e.opts.Now().Sub(started).Round(time.Second)))
}

func (e *Engine) bringUp(ctx context.Context, p provider.Provider, rec *state.Machine, machine config.Machine, provisionTimeout time.Duration) error {
	failed := func(stage string, err error) error {
		return fmt.Errorf("%s of %s failed: %w", stage, rec.Name, err)
	}
	launchCtx, cancel := context.WithTimeout(ctx, e.opts.LaunchTimeout)
	defer cancel()
	m, err := p.Launch(launchCtx, provider.Spec{Type: rec.Type, Name: rec.Name, Image: machine.Image, Labels: e.opts.Owner.Labels()})
	rec.ProviderID = m.ID
	if err != nil {
		return failed("launch", overran(launchCtx, err, e.opts.LaunchTimeout.String()))
	}
	if err := e.opts.Store.SetMachine(ctx, rec.Name, state.MachineProvisioning, m.ID, e.opts.Now()); err != nil {
		return failed("launch", err)
	}
	if err := p.Connect(launchCtx, m, e.opts.Jobs.CoordinatorPort()); err != nil {
		return failed("connect", overran(launchCtx, err, e.opts.LaunchTimeout.String()))
	}
	if err := e.provision(ctx, p, m, *rec, machine.Provision, provisionTimeout); err != nil {
		return failed("provision", err)
	}
	if err := e.opts.Store.SetMachine(ctx, rec.Name, state.MachineEnlisting, "", e.opts.Now()); err != nil {
		return failed("enlist", err)
	}
	joinCtx, cancelJoin := context.WithTimeout(ctx, e.opts.JoinTimeout)
	defer cancelJoin()
	shell := func(ctx context.Context, script string) ([]byte, error) { return p.Run(ctx, m, script) }
	if err := e.opts.Jobs.Enlist(joinCtx, rec.Name, shell); err != nil {
		return failed("enlist", overran(joinCtx, err, e.opts.JoinTimeout.String()))
	}
	if err := e.opts.Store.SetMachine(ctx, rec.Name, state.MachineReady, "", e.opts.Now()); err != nil {
		return failed("enlist", err)
	}
	return nil
}

func (e *Engine) provision(ctx context.Context, p provider.Provider, m provider.Machine, rec state.Machine, script string, timeout time.Duration) error {
	if strings.TrimSpace(script) == "" {
		return nil
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	log := state.ProvisionLog{Machine: rec.Name, StartedAt: e.opts.Now()}
	out, runErr := p.Run(runCtx, m, script)
	runErr = overran(runCtx, runErr, fmt.Sprintf("machines.provision_timeout = %s", timeout))
	log.EndedAt, log.Output = e.opts.Now(), out
	if runErr != nil {
		log.Error = runErr.Error()
	}
	if err := e.opts.Store.SaveProvisionLog(ctx, log); err != nil {
		return errors.Join(runErr, err)
	}
	if runErr != nil {
		return fmt.Errorf("%w; read its output with: trireme logs %s", runErr, rec.Name)
	}
	e.report(ctx, rec, KindProvisioned, fmt.Sprintf("provisioned %s in %s; read its output with: trireme logs %s",
		rec.Name, log.EndedAt.Sub(log.StartedAt).Round(time.Second), rec.Name))
	return nil
}

func overran(ctx context.Context, err error, limit string) error {
	if err != nil && errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return fmt.Errorf("did not finish within %s: %w", limit, err)
	}
	return err
}
