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
	KindStart        = "start"
	KindPlanLaunch   = "plan-launch"
	KindNoType       = "no-type"
	KindPoolFull     = "pool-full"
	KindCatalogStale = "catalog-stale"
	KindCovered      = "covered"
	KindBackoff      = "backoff"
	KindNameRefused  = "name-refused"
	KindEnlisted     = "enlisted"
	KindFailed       = "failed"
	KindDeleted      = "deleted"
	KindConfigError  = "config-error"

	catalogMaxAge     = 24 * time.Hour
	catalogRetryAfter = time.Hour

	// Measured on Boat's small, default and large types (2026-12-16): the
	// kernel shows at most 95% of the nominal memory, and the system with a
	// Takt worker holds up to 1.3 GB of that on a fresh machine.
	visibleMemoryShare = 0.95
	systemMemoryMB     = 1280

	// The job system does not always say that only room holds work (Takt
	// says so only when several machines could run it), so other waiting
	// work counts once it has had time to start.
	unmetAfter = 10 * time.Second
)

type Options struct {
	Jobs        jobsystem.Adapter
	Providers   []provider.Provider
	Store       *state.Store
	Now         func() time.Time
	Config      config.Layers
	CatalogPath string
	DryRun      bool
	// User and Host name this Trireme. Its machines carry them as labels,
	// and their names may use them.
	User string
	Host string
	// Rand gives {{rand}} in machine names. Nil means a random suffix.
	Rand func() string
	// Notify hears of the events that happen between passes, such as a
	// machine that joined or failed. It may be called from several
	// goroutines at once.
	Notify func(state.Event)
}

type Engine struct {
	opts             Options
	lastRefreshTried time.Time
	// base outlives each pass: launches and forwards run on it.
	base     context.Context
	inFlight sync.WaitGroup
	// reconnected holds when each offline machine's forward was restarted.
	reconnected map[string]time.Time
}

type Result struct {
	Pass     state.Pass
	Recorded []state.Event
}

func New(opts Options) *Engine {
	if opts.Rand == nil {
		opts.Rand = randomSuffix
	}
	return &Engine{opts: opts, base: context.Background(), reconnected: map[string]time.Time{}}
}

// Start records the start and takes up the machines an earlier run left:
// it connects the ready ones again and deletes those caught mid-launch.
func (e *Engine) Start(ctx context.Context, detail string) error {
	e.base = ctx
	if err := e.opts.Store.Record(ctx, state.Event{At: e.opts.Now(), Kind: KindStart, Detail: detail}); err != nil {
		return err
	}
	if e.opts.DryRun {
		return nil
	}
	return e.resume(ctx)
}

// Wait returns once every launch that a pass started has ended.
func (e *Engine) Wait() {
	e.inFlight.Wait()
}

func (e *Engine) Pass(ctx context.Context) (Result, error) {
	now := e.opts.Now()
	// base is the config of work from no project. It holds the settings
	// of the whole pool, such as machines.min.
	base, err := e.opts.Config.Resolve("")
	if err != nil {
		return Result{}, err
	}
	res := Result{Pass: state.Pass{At: now, DryRun: e.opts.DryRun, Waiting: []state.Waiting{}}}
	cat, err := e.catalog(ctx, now, &res)
	if err != nil {
		return res, err
	}
	work, err := e.opts.Jobs.Work(ctx)
	if err != nil {
		return res, fmt.Errorf("reading waiting work: %w", err)
	}
	if !e.opts.DryRun {
		if err := e.deleteFailedMachines(ctx, now); err != nil {
			return res, err
		}
		if err := e.reconcile(ctx, now, base); err != nil {
			return res, err
		}
	}
	poolSize, err := e.opts.Store.PoolSize(ctx)
	if err != nil {
		return res, err
	}
	coming, err := e.coming(ctx, now, cat)
	if err != nil {
		return res, err
	}
	launcher := &launcher{engine: e, now: now}
	configs := map[string]configResult{}

	slices.SortStableFunc(work, func(a, b jobsystem.Work) int {
		return a.WaitingSince.Compare(b.WaitingSince)
	})
	planned := 0
	for _, w := range work {
		waiting := state.Waiting{
			Work:         w.ID,
			Source:       w.Source,
			Cores:        w.Requirements.Cores,
			MemoryMB:     w.Requirements.MemoryMB,
			Traits:       w.Requirements.Traits,
			WaitingSince: w.WaitingSince,
		}
		if !w.WaitsForRoom && now.Sub(w.WaitingSince) < unmetAfter {
			waiting.Outcome = "left to the job system for now"
			res.Pass.Waiting = append(res.Pass.Waiting, waiting)
			continue
		}

		needs := describeNeeds(w.Requirements)
		noRoom := "job system: " + w.Reason
		if w.Reason == "" {
			noRoom = fmt.Sprintf("waited %s", now.Sub(w.WaitingSince).Round(time.Second))
		}
		event := state.Event{At: now, Work: w.ID}
		cfg, err := e.resolve(configs, w.Source)
		if err != nil {
			event.Kind = KindConfigError
			event.Detail = fmt.Sprintf("needs %s; %s; its config is broken: %v", needs, noRoom, err)
			waiting.Outcome = fmt.Sprintf("waits: config: %v", err)
			res.Pass.Waiting = append(res.Pass.Waiting, waiting)
			if err := e.recordUnlessRepeated(ctx, event, &res); err != nil {
				return res, err
			}
			continue
		}
		t, prov, ok := cheapest(cat, cfg, w.Requirements)
		var until time.Time
		var machine config.Machine
		if ok {
			machine, _ = cfg.Machine(prov)
			event.Config = machine.Key()
			if until, err = e.backoffUntil(ctx, prov, t.Name, event.Config); err != nil {
				return res, err
			}
		}
		launched := false
		switch m, covered := coming.claim(w.Requirements, event.Config); {
		case covered:
			event.Kind, event.Provider, event.Type, event.Machine = KindCovered, m.Provider, m.Type, m.Name
			event.Detail = fmt.Sprintf("needs %s; %s; %s %s, which is %s, will take it", needs, noRoom, m.Provider, m.Name, m.State)
			waiting.Outcome = fmt.Sprintf("waits for %s (%s)", m.Name, m.State)
		case !ok:
			event.Kind = KindNoType
			event.Detail = fmt.Sprintf("needs %s; %s; no machine type in the catalogue fits", needs, noRoom)
			waiting.Outcome = "fits no machine type"
		case now.Before(until):
			event.Kind, event.Provider, event.Type = KindBackoff, prov, t.Name
			event.Detail = fmt.Sprintf("needs %s; %s; %s %s failed and is not tried again before %s", needs, noRoom, prov, t.Name, until.Local().Format("15:04:05"))
			waiting.Outcome = fmt.Sprintf("waits: %s %s failed, next try at %s", prov, t.Name, until.Local().Format("15:04:05"))
		case poolSize+planned >= cfg.Machines.Max:
			event.Kind, event.Provider, event.Type = KindPoolFull, prov, t.Name
			event.Detail = fmt.Sprintf("needs %s; %s; %s %s would fit, but the pool is full at machines.max = %d", needs, noRoom, prov, t.Name, cfg.Machines.Max)
			waiting.Outcome = fmt.Sprintf("waits: the pool is full (machines.max = %d)", cfg.Machines.Max)
		default:
			event.Kind, event.Provider, event.Type = KindPlanLaunch, prov, t.Name
			event.Detail = fmt.Sprintf("needs %s; %s; %s %s is the cheapest type that fits, at $%.3f/h", needs, noRoom, prov, t.Name, t.HourlyUSD)
			waiting.Outcome = fmt.Sprintf("launch %s %s", prov, t.Name)
			if e.opts.DryRun {
				planned++
				waiting.Outcome = "would " + waiting.Outcome
				break
			}
			name, err := launcher.name(ctx, cfg, prov, t.Name)
			var refused *nameRefusedError
			if errors.As(err, &refused) {
				event.Kind = KindNameRefused
				event.Detail = fmt.Sprintf("needs %s; %s; %v", needs, noRoom, err)
				waiting.Outcome = "waits: no free machine name"
				break
			}
			if err != nil {
				return res, err
			}
			planned++
			launched = true
			event.Kind, event.Machine = KindLaunch, name
			waiting.Outcome = fmt.Sprintf("launching %s %s as %s", prov, t.Name, name)
		}
		res.Pass.Waiting = append(res.Pass.Waiting, waiting)
		if launched {
			if err := launcher.start(ctx, event, machine, cfg.Source()); err != nil {
				return res, err
			}
			res.Recorded = append(res.Recorded, event)
			continue
		}
		if err := e.recordUnlessRepeated(ctx, event, &res); err != nil {
			return res, err
		}
	}
	if err := e.keepMin(ctx, now, base, cat, launcher, poolSize+planned, &res); err != nil {
		return res, err
	}
	if err := e.opts.Store.SavePass(ctx, res.Pass); err != nil {
		return res, err
	}
	return res, nil
}

type configResult struct {
	cfg config.Config
	err error
}

// resolve gives the config for work from workDir, once per pass for each
// folder.
func (e *Engine) resolve(cache map[string]configResult, workDir string) (config.Config, error) {
	r, ok := cache[workDir]
	if !ok {
		r.cfg, r.err = e.opts.Config.Resolve(workDir)
		cache[workDir] = r
	}
	return r.cfg, r.err
}

func (e *Engine) recordUnlessRepeated(ctx context.Context, ev state.Event, res *Result) error {
	recorded, err := e.recordIfChanged(ctx, ev)
	if err != nil {
		return err
	}
	if recorded {
		res.Recorded = append(res.Recorded, ev)
	}
	return nil
}

// keepMin launches the cheapest machines until machines.min are up. They
// launch with the config of work from no project.
func (e *Engine) keepMin(ctx context.Context, now time.Time, cfg config.Config, cat catalog.Catalog, l *launcher, up int, res *Result) error {
	for ; up < cfg.Machines.Min; up++ {
		t, prov, ok := cheapest(cat, cfg, jobsystem.Requirements{})
		if !ok {
			return nil
		}
		machine, _ := cfg.Machine(prov)
		until, err := e.backoffUntil(ctx, prov, t.Name, machine.Key())
		if err != nil || now.Before(until) {
			return err
		}
		ev := state.Event{At: now, Kind: KindPlanLaunch, Provider: prov, Type: t.Name, Config: machine.Key(),
			Detail: fmt.Sprintf("machines.min = %d, and %d are up; %s %s is the cheapest type, at $%.3f/h", cfg.Machines.Min, up, prov, t.Name, t.HourlyUSD)}
		if e.opts.DryRun {
			if recorded, err := e.recordIfChanged(ctx, ev); err != nil || !recorded {
				return err
			}
			res.Recorded = append(res.Recorded, ev)
			continue
		}
		name, err := l.name(ctx, cfg, prov, t.Name)
		var refused *nameRefusedError
		if errors.As(err, &refused) {
			ev.Kind, ev.Detail = KindNameRefused, fmt.Sprintf("machines.min = %d; %v", cfg.Machines.Min, err)
			if recorded, err := e.recordIfChanged(ctx, ev); err != nil || !recorded {
				return err
			}
			res.Recorded = append(res.Recorded, ev)
			return nil
		}
		if err != nil {
			return err
		}
		ev.Kind, ev.Machine = KindLaunch, name
		if err := l.start(ctx, ev, machine, cfg.Source()); err != nil {
			return err
		}
		res.Recorded = append(res.Recorded, ev)
	}
	return nil
}

// recordIfChanged keeps the log to one line per decision: a pass runs every
// few seconds and mostly repeats the last one.
func (e *Engine) recordIfChanged(ctx context.Context, ev state.Event) (bool, error) {
	last, ok, err := e.opts.Store.LastEventFor(ctx, ev.Work)
	if err != nil {
		return false, err
	}
	if ok && last.Kind == ev.Kind && last.Provider == ev.Provider && last.Type == ev.Type && last.Machine == ev.Machine && last.Config == ev.Config && (ev.Kind != KindConfigError || last.Detail == ev.Detail) {
		return false, nil
	}
	return true, e.opts.Store.Record(ctx, ev)
}

func (e *Engine) catalog(ctx context.Context, now time.Time, res *Result) (catalog.Catalog, error) {
	cat, err := catalog.Load(e.opts.CatalogPath)
	missing := errors.Is(err, fs.ErrNotExist)
	if err != nil && !missing {
		return catalog.Catalog{}, err
	}
	if !missing && now.Sub(cat.RefreshedAt) < catalogMaxAge {
		return cat, nil
	}
	if !missing && now.Sub(e.lastRefreshTried) < catalogRetryAfter {
		return cat, nil
	}
	e.lastRefreshTried = now
	fresh, err := catalog.Refresh(ctx, e.opts.CatalogPath, e.opts.Providers, now)
	if err == nil {
		return fresh, nil
	}
	if missing {
		return catalog.Catalog{}, fmt.Errorf("no catalogue, and refreshing it failed: %w", err)
	}
	ev := state.Event{At: now, Kind: KindCatalogStale, Detail: fmt.Sprintf("refreshing the catalogue failed: %v; kept the one from %s", err, cat.RefreshedAt.Format(time.RFC3339))}
	if err := e.opts.Store.Record(ctx, ev); err != nil {
		return catalog.Catalog{}, err
	}
	res.Recorded = append(res.Recorded, ev)
	return cat, nil
}

// cheapest picks the cheapest type that fits, among the providers cfg has.
func cheapest(cat catalog.Catalog, cfg config.Config, r jobsystem.Requirements) (provider.MachineType, string, bool) {
	var best provider.MachineType
	bestProvider := ""
	for name, types := range cat.Providers {
		if _, ok := cfg.Machine(name); !ok {
			continue
		}
		for _, t := range types {
			if !fits(t, r) {
				continue
			}
			if bestProvider == "" || t.HourlyUSD < best.HourlyUSD || (t.HourlyUSD == best.HourlyUSD && name+t.Name < bestProvider+best.Name) {
				best, bestProvider = t, name
			}
		}
	}
	return best, bestProvider, bestProvider != ""
}

func fits(t provider.MachineType, r jobsystem.Requirements) bool {
	return t.Available &&
		t.VCPU >= r.Cores &&
		usableMemoryMB(t) >= r.MemoryMB &&
		hasTraits(t.Traits, r.Traits)
}

// usableMemoryMB is the most a job may ask for and still start on a fresh
// machine of type t. Takt starts a job only when the free memory covers it
// plus a headroom it keeps for the system: 5% of the machine's memory, at
// least 512 MB and at most 2 GB.
func usableMemoryMB(t provider.MachineType) int {
	total := int(float64(t.MemoryGB*1024) * visibleMemoryShare)
	headroom := min(max(total/20, 512), 2048)
	return total - systemMemoryMB - headroom
}

func hasTraits(have, want []string) bool {
	for _, t := range want {
		if !slices.Contains(have, t) {
			return false
		}
	}
	return true
}

func describeNeeds(r jobsystem.Requirements) string {
	s := fmt.Sprintf("%s, %s memory", Cores(r.Cores), formatMB(r.MemoryMB))
	if len(r.Traits) > 0 {
		s += ", " + strings.Join(r.Traits, ", ")
	}
	return s
}

func Cores(n int) string {
	if n == 1 {
		return "1 core"
	}
	return fmt.Sprintf("%d cores", n)
}

func formatMB(mb int) string {
	return fmt.Sprintf("%.1f GB", float64(mb)/1024)
}
