package boat

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"

	"github.com/zarpay/trireme/internal/provider"
)

const (
	// Boat stops a machine after an hour by default; pool machines run long jobs.
	launchTTL    = 24 * time.Hour
	readyTimeout = 5 * time.Minute
	pollEvery    = 3 * time.Second
	sshTries     = 10
)

type sandbox struct {
	ID       string            `json:"id"`
	Name     string            `json:"name"`
	Type     string            `json:"type"`
	State    string            `json:"state"`
	Hydrated bool              `json:"hydrated"`
	Error    string            `json:"error"`
	Labels   map[string]string `json:"labels"`
}

func (s sandbox) machine() provider.Machine {
	return provider.Machine{ID: s.ID, Name: s.Name, Type: s.Type, Labels: s.Labels}
}

func (s sandbox) stopped() bool {
	switch s.State {
	case "archiving", "archived", "error", "cancelled":
		return true
	}
	return false
}

func (p *Provider) Launch(ctx context.Context, spec provider.Spec) (provider.Machine, error) {
	if p.opts.CLI == "" {
		return provider.Machine{}, errNoCLI
	}
	req := struct {
		Type        string            `json:"type"`
		Name        string            `json:"name"`
		Labels      map[string]string `json:"labels"`
		TTLSeconds  int               `json:"ttlSeconds"`
		From        string            `json:"from,omitempty"`
		Environment string            `json:"environment,omitempty"`
		Org         string            `json:"org,omitempty"`
	}{
		Type:        spec.Type,
		Name:        spec.Name,
		Labels:      spec.Labels,
		TTLSeconds:  int(launchTTL.Seconds()),
		From:        spec.Image,
		Environment: p.opts.Environment,
		Org:         p.opts.Org,
	}
	var created struct {
		Sandbox sandbox `json:"sandbox"`
	}
	if err := p.call(ctx, http.MethodPost, "/sandboxes", nil, req, &created); err != nil {
		return provider.Machine{}, fmt.Errorf("creating %s: %w", spec.Name, err)
	}
	m := created.Sandbox.machine()
	if m.ID == "" {
		return m, fmt.Errorf("creating %s: Boat answered no sandbox id", spec.Name)
	}
	if !p.opts.Owner.Owns(m) {
		err := fmt.Errorf("creating %s: Boat's sandbox %s lacks the labels %v, so Trireme could not tell it is its own", spec.Name, m.ID, spec.Labels)
		// Delete would refuse it; only this create's answer ties the id to us.
		if delErr := p.deleteSandbox(ctx, m); delErr != nil {
			return m, errors.Join(err, delErr)
		}
		return provider.Machine{}, err
	}
	if err := p.waitReady(ctx, m); err != nil {
		return m, err
	}
	return m, p.waitSSH(ctx, m)
}

func (p *Provider) waitReady(ctx context.Context, m provider.Machine) error {
	deadline := time.Now().Add(readyTimeout)
	for {
		s, err := p.sandbox(ctx, m.ID)
		if err != nil {
			return fmt.Errorf("waiting for %s: %w", m.Name, err)
		}
		if s.stopped() {
			state := s.State
			if s.Error != "" {
				state += ": " + s.Error
			}
			return fmt.Errorf("%s (%s) is %s", m.Name, m.ID, state)
		}
		switch s.State {
		case "ready", "idle", "running":
			if s.Hydrated {
				return nil
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s (%s) is still %s and restoring its disk after %s", m.Name, m.ID, s.State, readyTimeout)
		}
		if err := sleep(ctx, pollEvery); err != nil {
			return err
		}
	}
}

func (p *Provider) waitSSH(ctx context.Context, m provider.Machine) error {
	var err error
	for range sshTries {
		if _, err = p.Run(ctx, m, "true"); err == nil {
			return nil
		}
		if err := sleep(ctx, pollEvery); err != nil {
			return err
		}
	}
	return fmt.Errorf("%s (%s) is ready but does not answer SSH: %w", m.Name, m.ID, err)
}

func (p *Provider) List(ctx context.Context, labels map[string]string) ([]provider.Machine, error) {
	q := url.Values{"limit": {"200"}}
	for k, v := range labels {
		q.Add("label", k+"="+v)
	}
	machines := []provider.Machine{}
	for {
		var page struct {
			Sandboxes []sandbox `json:"sandboxes"`
			PageInfo  struct {
				NextCursor string `json:"nextCursor"`
				HasMore    bool   `json:"hasMore"`
			} `json:"pageInfo"`
		}
		if err := p.call(ctx, http.MethodGet, "/sandboxes", q, nil, &page); err != nil {
			return nil, fmt.Errorf("listing sandboxes: %w", err)
		}
		for _, s := range page.Sandboxes {
			machines = append(machines, s.machine())
		}
		if !page.PageInfo.HasMore || page.PageInfo.NextCursor == "" {
			return machines, nil
		}
		q.Set("cursor", page.PageInfo.NextCursor)
	}
}

func (p *Provider) HasName(ctx context.Context, name string) (bool, error) {
	var page struct {
		Sandboxes []sandbox `json:"sandboxes"`
	}
	if err := p.call(ctx, http.MethodGet, "/sandboxes", url.Values{"name": {name}, "limit": {"1"}}, nil, &page); err != nil {
		return false, fmt.Errorf("listing sandboxes: %w", err)
	}
	return len(page.Sandboxes) > 0, nil
}

func (p *Provider) Alive(ctx context.Context, m provider.Machine) (bool, error) {
	s, err := p.sandbox(ctx, m.ID)
	if isNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("looking up %s (%s): %w", m.Name, m.ID, err)
	}
	return !s.stopped(), nil
}

func (p *Provider) KeepAlive(ctx context.Context, m provider.Machine, ttl time.Duration) error {
	body := map[string]int{"ttlSeconds": int(ttl.Seconds())}
	if err := p.call(ctx, http.MethodPatch, "/sandboxes/"+m.ID, nil, body, nil); err != nil {
		return fmt.Errorf("extending the TTL of %s (%s): %w", m.Name, m.ID, err)
	}
	return nil
}

func (p *Provider) Delete(ctx context.Context, m provider.Machine) error {
	s, err := p.sandbox(ctx, m.ID)
	if isNotFound(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("deleting %s: %w", m.Name, err)
	}
	// Boat's labels, not the caller's copy, so a wrong id never deletes another's machine.
	if !p.opts.Owner.Owns(s.machine()) {
		return fmt.Errorf("deleting %s (%s): %w", m.Name, m.ID, provider.ErrNotOwned)
	}
	return p.deleteSandbox(ctx, m)
}

func (p *Provider) deleteSandbox(ctx context.Context, m provider.Machine) error {
	if err := p.call(ctx, http.MethodDelete, "/sandboxes/"+m.ID, nil, nil, nil); err != nil {
		return fmt.Errorf("deleting %s (%s): %w", m.Name, m.ID, err)
	}
	return nil
}

func (p *Provider) sandbox(ctx context.Context, id string) (sandbox, error) {
	var got struct {
		Sandbox sandbox `json:"sandbox"`
	}
	err := p.call(ctx, http.MethodGet, "/sandboxes/"+id, nil, nil, &got)
	return got.Sandbox, err
}

func (p *Provider) Run(ctx context.Context, m provider.Machine, script string) ([]byte, error) {
	if p.opts.CLI == "" {
		return nil, errNoCLI
	}
	var out bytes.Buffer
	cmd := p.command(ctx, "ssh", m.ID, "--", script)
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		return out.Bytes(), fmt.Errorf("running a command on %s: %w", m.Name, err)
	}
	return out.Bytes(), nil
}
