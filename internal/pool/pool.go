package pool

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zarpay/trireme/internal/catalog"
	"github.com/zarpay/trireme/internal/config"
	"github.com/zarpay/trireme/internal/jobsystem"
	"github.com/zarpay/trireme/internal/provider"
	"github.com/zarpay/trireme/internal/state"
)

const (
	KindStart           = "start"
	KindPlanLaunch      = "plan-launch"
	KindNoType          = "no-type"
	KindPoolFull        = "pool-full"
	KindCatalogStale    = "catalog-stale"
	KindCovered         = "covered"
	KindBackoff         = "backoff"
	KindNameRefused     = "name-refused"
	KindConfigError     = "config-error"
	KindLaunch          = "launch"
	KindProvisioned     = "provisioned"
	KindEnlisted        = "enlisted"
	KindFailed          = "failed"
	KindInterrupted     = "interrupted"
	KindDeleted         = "deleted"
	KindDeleteFailed    = "delete-failed"
	KindConnectFailed   = "connect-failed"
	KindRetire          = "retire"
	KindKept            = "kept"
	KindVanished        = "vanished"
	KindRemoved         = "removed"
	KindLost            = "lost"
	KindReconnect       = "reconnect"
	KindOffline         = "offline"
	KindKeepAliveFailed = "keep-alive-failed"
	KindAbandoned       = "abandoned"
)

const (
	catalogMaxAge     = 24 * time.Hour
	catalogRetryAfter = time.Hour

	// Takt marks work as waiting for room only when several machines could run it.
	unmetAfter = 10 * time.Second
)

type Options struct {
	Jobs          jobsystem.Adapter
	Provider      provider.Provider
	Store         *state.Store
	Now           func() time.Time
	Config        config.Layers
	CatalogPath   string
	DryRun        bool
	Owner         provider.Owner
	Rand          func() string
	JoinTimeout   time.Duration
	LaunchTimeout time.Duration
	Notify        func(state.Event) // called from launch goroutines too
}

type Engine struct {
	opts     Options
	inFlight sync.WaitGroup

	lastGood         config.Config
	hasGood          bool
	lastRefreshTried time.Time
	reconnected      map[string]time.Time
	keptAlive        map[string]time.Time
}

func New(opts Options) *Engine {
	if opts.Rand == nil {
		opts.Rand = randomSuffix
	}
	if opts.JoinTimeout == 0 {
		opts.JoinTimeout = 5 * time.Minute
	}
	if opts.LaunchTimeout == 0 {
		opts.LaunchTimeout = 15 * time.Minute
	}
	if opts.Notify == nil {
		opts.Notify = func(state.Event) {}
	}
	return &Engine{
		opts:        opts,
		reconnected: map[string]time.Time{},
		keptAlive:   map[string]time.Time{},
	}
}

func (e *Engine) Start(ctx context.Context, detail string) error {
	if err := e.opts.Store.Record(ctx, state.Event{At: e.opts.Now(), Kind: KindStart, Detail: detail}); err != nil {
		return err
	}
	if e.opts.DryRun {
		return nil
	}
	return e.resume(ctx)
}

func (e *Engine) Wait() {
	e.inFlight.Wait()
}

func (e *Engine) Pass(ctx context.Context) (state.Pass, error) {
	now := e.opts.Now()
	p := &planner{Engine: e, now: now}
	p.pass = state.Pass{At: now, DryRun: e.opts.DryRun, Waiting: []state.Waiting{}}
	err := p.run(ctx)
	return p.pass, err
}

type planner struct {
	*Engine
	now    time.Time
	cat    catalog.Catalog
	coming []state.Machine
	up     int
	pass   state.Pass
}

func (p *planner) run(ctx context.Context) error {
	base, cfgErr := p.opts.Config.Resolve("")
	if cfgErr == nil {
		p.lastGood, p.hasGood = base, true
	}
	// Machines bill while they run, so tending them waits for no config or catalogue.
	if !p.opts.DryRun {
		if err := p.tend(ctx, p.now); err != nil {
			return err
		}
	}
	if cfgErr != nil {
		return cfgErr
	}

	var err error
	if p.cat, err = p.catalog(ctx); err != nil {
		return err
	}
	work, err := p.opts.Jobs.Work(ctx)
	if err != nil {
		return fmt.Errorf("reading waiting work: %w", err)
	}
	if p.up, err = p.opts.Store.PoolSize(ctx); err != nil {
		return err
	}
	if p.coming, err = p.comingMachines(ctx); err != nil {
		return err
	}

	slices.SortStableFunc(work, func(a, b jobsystem.Work) int { return a.WaitingSince.Compare(b.WaitingSince) })
	for _, w := range work {
		outcome, err := p.place(ctx, w, base.Machines.Max)
		if err != nil {
			return err
		}
		p.pass.Waiting = append(p.pass.Waiting, state.Waiting{
			Work:         w.ID,
			Source:       w.Source,
			Cores:        w.Requirements.Cores,
			MemoryMB:     w.Requirements.MemoryMB,
			Traits:       w.Requirements.Traits,
			WaitingSince: w.WaitingSince,
			Outcome:      outcome,
		})
	}
	if err := p.keepMin(ctx, base); err != nil {
		return err
	}
	return p.opts.Store.SavePass(ctx, p.pass)
}

func (p *planner) place(ctx context.Context, w jobsystem.Work, maxUp int) (string, error) {
	if !w.WaitsForRoom && p.now.Sub(w.WaitingSince) < unmetAfter {
		return "left to the job system for now", nil
	}
	reason := "job system: " + w.Reason
	if w.Reason == "" {
		reason = fmt.Sprintf("waited %s", p.now.Sub(w.WaitingSince).Round(time.Second))
	}
	why := fmt.Sprintf("needs %s; %s", Needs(w.Requirements), reason)
	ev := state.Event{At: p.now, Work: w.ID}

	cfg, err := p.opts.Config.Resolve(w.Source)
	if err != nil {
		ev.Kind, ev.Detail = KindConfigError, fmt.Sprintf("%s; its config is broken: %v", why, err)
		return fmt.Sprintf("waits: config: %v", err), p.record(ctx, ev)
	}
	t, fits := p.cheapest(w.Requirements)
	if fits {
		ev.Config = cfg.Machine().Key()
	}
	if m, ok := p.claim(w.Requirements, ev.Config); ok {
		ev.Kind, ev.Provider, ev.Type, ev.Machine = KindCovered, m.Provider, m.Type, m.Name
		ev.Detail = fmt.Sprintf("%s; %s %s, which is %s, will take it", why, m.Provider, m.Name, m.State)
		return fmt.Sprintf("waits for %s (%s)", m.Name, m.State), p.record(ctx, ev)
	}
	if !fits {
		ev.Kind, ev.Detail = KindNoType, why+"; no machine type in the catalogue fits"
		return "fits no machine type", p.record(ctx, ev)
	}

	prov := p.opts.Provider.Name()
	ev.Provider, ev.Type = prov, t.Name
	until, err := p.backoffUntil(ctx, ev)
	if err != nil {
		return "", err
	}
	if p.now.Before(until) {
		next := until.Local().Format(time.TimeOnly)
		ev.Kind = KindBackoff
		ev.Detail = fmt.Sprintf("%s; %s %s failed and is not tried again before %s", why, prov, t.Name, next)
		return fmt.Sprintf("waits: %s %s failed, next try at %s", prov, t.Name, next), p.record(ctx, ev)
	}
	if p.up >= maxUp {
		ev.Kind = KindPoolFull
		ev.Detail = fmt.Sprintf("%s; %s %s would fit, but the pool is full at machines.max = %d", why, prov, t.Name, maxUp)
		return fmt.Sprintf("waits: the pool is full (machines.max = %d)", maxUp), p.record(ctx, ev)
	}

	ev.Kind = KindPlanLaunch
	ev.Detail = fmt.Sprintf("%s; %s %s is the cheapest type that fits, at $%.3f/h", why, prov, t.Name, t.HourlyUSD)
	if p.opts.DryRun {
		p.up++
		return fmt.Sprintf("would launch %s %s", prov, t.Name), p.record(ctx, ev)
	}
	name, err := p.launch(ctx, ev, cfg, why)
	if err != nil {
		return "", err
	}
	if name == "" {
		return "waits: no free machine name", nil
	}
	return fmt.Sprintf("launching %s %s as %s", prov, t.Name, name), nil
}

func (p *planner) keepMin(ctx context.Context, cfg config.Config) error {
	for p.up < cfg.Machines.Min {
		t, ok := p.cheapest(jobsystem.Requirements{})
		if !ok {
			return nil
		}
		prov := p.opts.Provider.Name()
		ev := state.Event{At: p.now, Kind: KindPlanLaunch, Provider: prov, Type: t.Name, Config: cfg.Machine().Key()}
		until, err := p.backoffUntil(ctx, ev)
		if err != nil || p.now.Before(until) {
			return err
		}
		why := fmt.Sprintf("machines.min = %d", cfg.Machines.Min)
		ev.Detail = fmt.Sprintf("%s, and %d are up; %s %s is the cheapest type, at $%.3f/h", why, p.up, prov, t.Name, t.HourlyUSD)
		if p.opts.DryRun {
			p.up++
			if err := p.record(ctx, ev); err != nil {
				return err
			}
			continue
		}
		if name, err := p.launch(ctx, ev, cfg, why); err != nil || name == "" {
			return err
		}
	}
	return nil
}

func (p *planner) launch(ctx context.Context, ev state.Event, cfg config.Config, why string) (string, error) {
	name, err := p.name(ctx, cfg.Machines.Name, ev.Type)
	var refused *nameRefusedError
	if errors.As(err, &refused) {
		ev.Kind, ev.Detail = KindNameRefused, fmt.Sprintf("%s; %v", why, err)
		return "", p.record(ctx, ev)
	}
	if err != nil {
		return "", err
	}
	ev.Kind, ev.Machine = KindLaunch, name
	rec := state.Machine{
		Name:      name,
		Provider:  ev.Provider,
		Type:      ev.Type,
		Config:    ev.Config,
		State:     state.MachineLaunching,
		CreatedAt: ev.At,
		UpdatedAt: ev.At,
	}
	if err := p.opts.Store.AddMachine(ctx, rec); err != nil {
		return "", err
	}
	if err := p.opts.Store.Record(ctx, ev); err != nil {
		return "", err
	}
	p.opts.Notify(ev)
	machine := cfg.Machine().Render(name, ev.Type)
	p.inFlight.Add(1)
	go func() {
		defer p.inFlight.Done()
		p.Engine.launch(ctx, rec, machine, cfg.Machines.ProvisionTimeout)
	}()
	p.up++
	return name, nil
}

func (p *planner) record(ctx context.Context, ev state.Event) error {
	last, ok, err := p.opts.Store.LastEventFor(ctx, ev.Work)
	if err != nil {
		return err
	}
	last.At = ev.At
	if ev.Kind != KindConfigError {
		last.Detail = ev.Detail
	}
	if ok && last == ev {
		return nil
	}
	if err := p.opts.Store.Record(ctx, ev); err != nil {
		return err
	}
	p.opts.Notify(ev)
	return nil
}

func (p *planner) catalog(ctx context.Context) (catalog.Catalog, error) {
	cat, err := catalog.Load(p.opts.CatalogPath)
	missing := errors.Is(err, fs.ErrNotExist)
	if err != nil && !missing {
		return catalog.Catalog{}, err
	}
	if !missing && (p.now.Sub(cat.RefreshedAt) < catalogMaxAge || p.now.Sub(p.lastRefreshTried) < catalogRetryAfter) {
		return cat, nil
	}
	p.lastRefreshTried = p.now
	fresh, err := catalog.Refresh(ctx, p.opts.CatalogPath, p.opts.Provider, p.now)
	if err == nil {
		return fresh, nil
	}
	if missing {
		return catalog.Catalog{}, fmt.Errorf("no catalogue, and refreshing it failed: %w", err)
	}
	ev := state.Event{At: p.now, Kind: KindCatalogStale, Detail: fmt.Sprintf(
		"refreshing the catalogue failed: %v; kept the one from %s", err, cat.RefreshedAt.Format(time.RFC3339))}
	if err := p.opts.Store.Record(ctx, ev); err != nil {
		return catalog.Catalog{}, err
	}
	p.opts.Notify(ev)
	return cat, nil
}

func (p *planner) cheapest(r jobsystem.Requirements) (provider.MachineType, bool) {
	var best provider.MachineType
	found := false
	for _, t := range p.cat.Types {
		if !t.Available || !p.fits(t, r) {
			continue
		}
		cheaper := t.HourlyUSD < best.HourlyUSD
		tie := t.HourlyUSD == best.HourlyUSD && t.Name < best.Name
		if !found || cheaper || tie {
			best, found = t, true
		}
	}
	return best, found
}

func (e *Engine) fits(t provider.MachineType, r jobsystem.Requirements) bool {
	for _, trait := range r.Traits {
		if !slices.Contains(t.Traits, trait) {
			return false
		}
	}
	return e.opts.Jobs.Admits(r, t.MemoryMB, t.VCPU)
}

func Needs(r jobsystem.Requirements) string {
	cores := "1 core"
	if r.Cores != 1 {
		cores = fmt.Sprintf("%d cores", r.Cores)
	}
	s := fmt.Sprintf("%s, %.1f GB memory", cores, float64(r.MemoryMB)/1024)
	if len(r.Traits) > 0 {
		s += ", " + strings.Join(r.Traits, ", ")
	}
	return s
}

func (e *Engine) report(ctx context.Context, r state.Machine, kind, detail string) {
	ev := state.Event{
		At:       e.opts.Now(),
		Kind:     kind,
		Machine:  r.Name,
		Provider: r.Provider,
		Type:     r.Type,
		Config:   r.Config,
		Detail:   detail,
	}
	if err := e.opts.Store.Record(ctx, ev); err != nil {
		ev.Detail += fmt.Sprintf(" (not recorded: %v)", err)
	}
	e.opts.Notify(ev)
}
