package boat

import (
	"bytes"
	"context"
	"fmt"
	"strconv"
	"time"

	"github.com/zarpay/trireme/internal/provider"
)

const (
	forwardRetryMax = 30 * time.Second
	// A forward that ran this long was healthy, so its next restart is quick.
	forwardHealthy = time.Minute
	reachTries     = 30
	// The machine end of a forward can die while `boat forward` here keeps
	// running, so the machine is checked, not only the process.
	forwardCheckEvery = 30 * time.Second
	forwardMisses     = 2
)

type forward struct {
	cancel context.CancelFunc
	done   chan struct{}
}

// Connect runs `boat forward --reverse`, which Boat's API does not offer, and
// starts it again whenever it exits. It returns once the machine reaches the
// port, or ctx ends.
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
	for restart := false; ; restart = true {
		if restart {
			// The machine's sshd may still hold the port of the forward that
			// died, and then the new one cannot bind it.
			if _, err := p.Run(ctx, m, fmt.Sprintf("sudo fuser -k -n tcp %d >/dev/null 2>&1 || true", port)); err != nil {
				fmt.Fprintf(p.opts.Log, "%s  could not free port %d on %s: %v\n", time.Now().Format("2006-01-02 15:04:05"), port, m.Name, err)
			}
		}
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
		fmt.Fprintf(p.opts.Log, "%s  the forward for %s (%s) exited (%v: %s); starting it again in %s\n",
			time.Now().Format("2006-01-02 15:04:05"), m.Name, m.ID, err, tail(out.Bytes(), 3), delay)
		select {
		case <-ctx.Done():
			return
		case <-time.After(delay):
		}
		delay = min(delay*2, forwardRetryMax)
	}
}

// watch stops the forward when the machine no longer reaches the port
// through it, so that supervise starts a new one.
func (p *Provider) watch(ctx context.Context, stop context.CancelFunc, m provider.Machine, port int) {
	probe := fmt.Sprintf("(exec 3<>/dev/tcp/127.0.0.1/%d) 2>/dev/null", port)
	misses := 0
	ticker := time.NewTicker(forwardCheckEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if _, err := p.Run(ctx, m, probe); err == nil {
			misses = 0
			continue
		}
		if ctx.Err() != nil {
			return
		}
		misses++
		if misses >= forwardMisses {
			fmt.Fprintf(p.opts.Log, "%s  %s no longer reaches port %d through its forward; stopping it\n", time.Now().Format("2006-01-02 15:04:05"), m.Name, port)
			stop()
			return
		}
	}
}

// Disconnect stops the machine's forward and waits until it has exited.
func (p *Provider) Disconnect(m provider.Machine) {
	p.mu.Lock()
	f, ok := p.forwards[m.ID]
	delete(p.forwards, m.ID)
	p.mu.Unlock()
	if !ok {
		return
	}
	f.cancel()
	<-f.done
}

// Close stops every forward, so that none outlives Trireme.
func (p *Provider) Close() error {
	p.mu.Lock()
	all := make([]*forward, 0, len(p.forwards))
	for id, f := range p.forwards {
		all = append(all, f)
		delete(p.forwards, id)
	}
	p.mu.Unlock()
	for _, f := range all {
		f.cancel()
		<-f.done
	}
	return nil
}
