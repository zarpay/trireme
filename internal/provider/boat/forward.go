package boat

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"time"

	"github.com/zarpay/trireme/internal/provider"
)

const (
	reachTries        = 30
	forwardRetryMax   = 30 * time.Second
	forwardHealthy    = time.Minute
	forwardCheckEvery = 30 * time.Second
	forwardMisses     = 2
)

type forward struct {
	cancel context.CancelFunc
	done   chan struct{}
}

func (p *Provider) Connect(ctx context.Context, m provider.Machine, port int) error {
	if p.opts.CLI == "" {
		return errNoCLI
	}
	p.mu.Lock()
	if _, ok := p.forwards[m.ID]; !ok {
		fctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		f := &forward{cancel: cancel, done: make(chan struct{})}
		p.forwards[m.ID] = f
		go func() {
			defer close(f.done)
			p.supervise(fctx, m, port)
		}()
	}
	p.mu.Unlock()

	probe := fmt.Sprintf("for i in $(seq %d); do (exec 3<>/dev/tcp/127.0.0.1/%d) 2>/dev/null && exit 0; sleep 1; done; exit 1", reachTries, port)
	if out, err := p.Run(ctx, m, probe); err != nil {
		p.Disconnect(m)
		return fmt.Errorf("%s does not reach port %d through the forward: %w: %s", m.Name, port, err, tail(out, 5))
	}
	return nil
}

func (p *Provider) supervise(ctx context.Context, m provider.Machine, port int) {
	delay := time.Second
	for {
		var out bytes.Buffer
		run, stop := context.WithCancel(ctx)
		cmd := p.command(run, "forward", m.ID, "--reverse", "--local", strconv.Itoa(port))
		cmd.Stdout = &out
		cmd.Stderr = &out
		started := time.Now()
		go p.watch(run, stop, m, port)
		err := cmd.Run()
		stop()
		if ctx.Err() != nil {
			return
		}
		if time.Since(started) > forwardHealthy {
			delay = time.Second
		}
		p.logf("the forward for %s (%s) exited (%v: %s); starting it again in %s", m.Name, m.ID, err, tail(out.Bytes(), 3), delay)
		if sleep(ctx, delay) != nil {
			return
		}
		delay = min(delay*2, forwardRetryMax)
		// The machine's sshd can still hold the port of the forward that died.
		if _, err := p.Run(ctx, m, fmt.Sprintf("sudo fuser -k -n tcp %d >/dev/null 2>&1 || true", port)); err != nil {
			p.logf("could not free port %d on %s: %v", port, m.Name, err)
		}
	}
}

func (p *Provider) watch(ctx context.Context, stop context.CancelFunc, m provider.Machine, port int) {
	probe := fmt.Sprintf("(exec 3<>/dev/tcp/127.0.0.1/%d) 2>/dev/null", port)
	ticker := time.NewTicker(forwardCheckEvery)
	defer ticker.Stop()
	for misses := 0; misses < forwardMisses; {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if _, err := p.Run(ctx, m, probe); err == nil {
			misses = 0
		} else if ctx.Err() == nil {
			misses++
		}
	}
	p.logf("%s no longer reaches port %d through its forward; stopping it", m.Name, port)
	stop()
}

func (p *Provider) Disconnect(m provider.Machine) {
	p.mu.Lock()
	f, ok := p.forwards[m.ID]
	delete(p.forwards, m.ID)
	p.mu.Unlock()
	if ok {
		f.cancel()
		<-f.done
	}
}

func (p *Provider) Close() error {
	p.mu.Lock()
	ids := slices.Collect(maps.Keys(p.forwards))
	p.mu.Unlock()
	for _, id := range ids {
		p.Disconnect(provider.Machine{ID: id})
	}
	return nil
}
