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
	Providers     []provider.Provider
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
	opts      Options
	providers map[string]provider.Provider
	inFlight  sync.WaitGroup

	lastGood         config.Config
	hasGood          bool
	lastRefreshTried time.Time
	reconnected      map[string]time.Time
	keptAlive        map[string]time.Time
}

type Result struct {
	Pass     state.Pass
	Recorded []state.Event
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
	e := &Engine{
		opts:        opts,
		providers:   map[string]provider.Provider{},
		reconnected: map[string]time.Time{},
		keptAlive:   map[string]time.Time{},
	}
	for _, p := range opts.Providers {
		e.providers[p.Name()] = p
	}
	return e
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

func (e *Engine) Pass(ctx context.Context) (Result, error) {
	now := e.opts.Now()
	p := &planner{Engine: e, now: now}
	p.res.Pass = state.Pass{At: now, DryRun: e.opts.DryRun, Waiting: []state.Waiting{}}
	err := p.run(ctx)
	return p.res, err
}

type planner struct {
	*Engine
	now    time.Time
	cat    catalog.Catalog
	coming []state.Machine
	up     int
	res    Result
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
		p.res.Pass.Waiting = append(p.res.Pass.Waiting, state.Waiting{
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
	return p.opts.Store.SavePass(ctx, p.res.Pass)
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
	t, prov, fits := p.cheapest(cfg, w.Requirements)
	if fits {
		machine, _ := cfg.Machine(prov)
		ev.Config = machine.Key()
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
	name, err := p.launch(ctx, ev, cfg)
	var refused *nameRefusedError
	if errors.As(err, &refused) {
		ev.Kind, ev.Detail = KindNameRefused, fmt.Sprintf("%s; %v", why, err)
		return "waits: no free machine name", p.record(ctx, ev)
	}
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("launching %s %s as %s", prov, t.Name, name), nil
}

func (p *planner) keepMin(ctx context.Context, cfg config.Config) error {
	for p.up < cfg.Machines.Min {
		t, prov, ok := p.cheapest(cfg, jobsystem.Requirements{})
		if !ok {
			return nil
		}
		machine, _ := cfg.Machine(prov)
		ev := state.Event{At: p.now, Kind: KindPlanLaunch, Provider: prov, Type: t.Name, Config: machine.Key()}
		until, err := p.backoffUntil(ctx, ev)
		if err != nil || p.now.Before(until) {
			return err
		}
		ev.Detail = fmt.Sprintf("machines.min = %d, and %d are up; %s %s is the cheapest type, at $%.3f/h",
			cfg.Machines.Min, p.up, prov, t.Name, t.HourlyUSD)
		if p.opts.DryRun {
			p.up++
			if err := p.record(ctx, ev); err != nil {
				return err
			}
			continue
		}
		_, err = p.launch(ctx, ev, cfg)
		var refused *nameRefusedError
		if errors.As(err, &refused) {
			ev.Kind, ev.Detail = KindNameRefused, fmt.Sprintf("machines.min = %d; %v", cfg.Machines.Min, err)
			return p.record(ctx, ev)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

func (p *planner) launch(ctx context.Context, ev state.Event, cfg config.Config) (string, error) {
	prov := p.providers[ev.Provider]
	name, err := p.name(ctx, prov, cfg.Machines.Name, ev.Type)
	if err != nil {
		return "", err
	}
	ev.Kind, ev.Machine = KindLaunch, name
	if err := p.start(ctx, prov, ev, cfg); err != nil {
		return "", err
	}
	p.up++
	p.res.Recorded = append(p.res.Recorded, ev)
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
	p.res.Recorded = append(p.res.Recorded, ev)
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
	fresh, err := catalog.Refresh(ctx, p.opts.CatalogPath, p.opts.Providers, p.now)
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
	p.res.Recorded = append(p.res.Recorded, ev)
	return cat, nil
}

func (p *planner) cheapest(cfg config.Config, r jobsystem.Requirements) (provider.MachineType, string, bool) {
	var best provider.MachineType
	bestProvider := ""
	for name, types := range p.cat.Providers {
		_, configured := cfg.Machine(name)
		if _, open := p.providers[name]; !configured || !open {
			continue
		}
		for _, t := range types {
			if !t.Available || !p.fits(t, r) {
				continue
			}
			cheaper := t.HourlyUSD < best.HourlyUSD
			tie := t.HourlyUSD == best.HourlyUSD && name+t.Name < bestProvider+best.Name
			if bestProvider == "" || cheaper || tie {
				best, bestProvider = t, name
			}
		}
	}
	return best, bestProvider, bestProvider != ""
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
	if e.opts.Notify != nil {
		e.opts.Notify(ev)
	}
}
