package boat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/zarpay/trireme/internal/provider"
)

const (
	// Boat stops a machine an hour after it starts unless told otherwise. A
	// pool machine may run long jobs, and one Trireme lost track of must not
	// run for ever, so it gets a day.
	launchTTL = 24 * time.Hour

	readyTimeout = 5 * time.Minute
	pollEvery    = 3 * time.Second
	sshTries     = 10
)

type sandbox struct {
	ID     string            `json:"id"`
	Name   string            `json:"name"`
	Type   string            `json:"type"`
	State  string            `json:"state"`
	Error  *string           `json:"error"`
	Labels map[string]string `json:"labels"`
}

func (s sandbox) machine() provider.Machine {
	labels := s.Labels
	if labels == nil {
		labels = map[string]string{}
	}
	return provider.Machine{ID: s.ID, Name: s.Name, Type: s.Type, Labels: labels}
}

func (p *Provider) Launch(ctx context.Context, spec provider.Spec) (provider.Machine, error) {
	if p.opts.CLI == "" {
		return provider.Machine{}, errNoCLI
	}
	req := map[string]any{
		"type":       spec.Type,
		"name":       spec.Name,
		"labels":     spec.Labels,
		"ttlSeconds": int(launchTTL.Seconds()),
	}
	if spec.Image != "" {
		req["from"] = spec.Image
	}
	if p.opts.Environment != "" {
		req["environment"] = p.opts.Environment
	}
	if p.opts.Org != "" {
		req["org"] = p.opts.Org
	}
	var created struct {
		Sandbox sandbox `json:"sandbox"`
	}
	if err := p.call(ctx, http.MethodPost, "/sandboxes", nil, req, nil, &created); err != nil {
		return provider.Machine{}, fmt.Errorf("creating %s: %w", spec.Name, err)
	}
	m := created.Sandbox.machine()
	if m.ID == "" {
		return m, fmt.Errorf("creating %s: Boat answered no sandbox id", spec.Name)
	}
	if missing := missingLabels(m.Labels, spec.Labels); len(missing) > 0 {
		err := fmt.Errorf("creating %s: Boat's sandbox %s lacks the labels %s, so Trireme could not tell it is its own", spec.Name, m.ID, strings.Join(missing, ", "))
		// Only the create's answer ties this id to this launch, so it is
		// deleted here, without the label check that Delete makes.
		if delErr := p.deleteSandbox(ctx, m); delErr != nil {
			return m, errors.Join(err, delErr)
		}
		return provider.Machine{}, err
	}
	if err := p.waitReady(ctx, m); err != nil {
		return m, err
	}
	if err := p.waitSSH(ctx, m); err != nil {
		return m, err
	}
	return m, nil
}

func (p *Provider) waitReady(ctx context.Context, m provider.Machine) error {
	deadline := time.Now().Add(readyTimeout)
	for {
		s, err := p.sandbox(ctx, m.ID)
		if err != nil {
			return fmt.Errorf("waiting for %s: %w", m.Name, err)
		}
		switch s.State {
		case "ready", "idle", "running":
			return nil
		case "error", "cancelled", "archived", "archiving":
			reason := ""
			if s.Error != nil {
				reason = ": " + *s.Error
			}
			return fmt.Errorf("%s (%s) is %s%s", m.Name, m.ID, s.State, reason)
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s (%s) is still %s after %s", m.Name, m.ID, s.State, readyTimeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollEvery):
		}
	}
}

// A machine Boat just called ready can refuse its first SSH connections.
func (p *Provider) waitSSH(ctx context.Context, m provider.Machine) error {
	var err error
	for range sshTries {
		if _, err = p.Run(ctx, m, "true"); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollEvery):
		}
	}
	return fmt.Errorf("%s (%s) is ready but does not answer SSH: %w", m.Name, m.ID, err)
}

func (p *Provider) List(ctx context.Context, labels map[string]string) ([]provider.Machine, error) {
	q := url.Values{"limit": {"200"}}
	for k, v := range labels {
		q.Add("label", k+"="+v)
	}
	return p.list(ctx, q)
}

func (p *Provider) HasName(ctx context.Context, name string) (bool, error) {
	var page struct {
		Sandboxes []sandbox `json:"sandboxes"`
	}
	if err := p.call(ctx, http.MethodGet, "/sandboxes", url.Values{"name": {name}, "limit": {"1"}}, nil, nil, &page); err != nil {
		return false, fmt.Errorf("listing sandboxes: %w", err)
	}
	return len(page.Sandboxes) > 0, nil
}

func (p *Provider) list(ctx context.Context, q url.Values) ([]provider.Machine, error) {
	machines := []provider.Machine{}
	for {
		var page struct {
			Sandboxes []sandbox `json:"sandboxes"`
			PageInfo  struct {
				NextCursor *string `json:"nextCursor"`
				HasMore    bool    `json:"hasMore"`
			} `json:"pageInfo"`
		}
		if err := p.call(ctx, http.MethodGet, "/sandboxes", q, nil, nil, &page); err != nil {
			return nil, fmt.Errorf("listing sandboxes: %w", err)
		}
		for _, s := range page.Sandboxes {
			machines = append(machines, s.machine())
		}
		if !page.PageInfo.HasMore || page.PageInfo.NextCursor == nil {
			return machines, nil
		}
		q.Set("cursor", *page.PageInfo.NextCursor)
	}
}

func missingLabels(have, want map[string]string) []string {
	missing := []string{}
	for _, k := range slices.Sorted(maps.Keys(want)) {
		if v, ok := have[k]; !ok || v != want[k] {
			missing = append(missing, k+"="+want[k])
		}
	}
	return missing
}

// stopped are the states of a sandbox that no longer runs: Boat stops a
// sandbox at its TTL and reports it archived, and a create that got no
// machine ends cancelled.
var stopped = []string{"archiving", "archived", "error", "cancelled"}

func (p *Provider) Alive(ctx context.Context, m provider.Machine) (bool, error) {
	s, err := p.sandbox(ctx, m.ID)
	var se *statusError
	if errors.As(err, &se) && se.code == http.StatusNotFound {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("looking up %s (%s): %w", m.Name, m.ID, err)
	}
	return !slices.Contains(stopped, s.State), nil
}

// KeepAlive sets Boat's TTL, which counts from the PATCH.
func (p *Provider) KeepAlive(ctx context.Context, m provider.Machine, ttl time.Duration) error {
	body := map[string]any{"ttlSeconds": int(ttl.Seconds())}
	if err := p.call(ctx, http.MethodPatch, "/sandboxes/"+m.ID, nil, body, nil, nil); err != nil {
		return fmt.Errorf("extending the TTL of %s (%s): %w", m.Name, m.ID, err)
	}
	return nil
}

// Delete checks the labels on Boat's own record, not the caller's copy, so
// that a wrong id never deletes someone else's machine.
func (p *Provider) Delete(ctx context.Context, m provider.Machine) error {
	s, err := p.sandbox(ctx, m.ID)
	var se *statusError
	if errors.As(err, &se) && se.code == http.StatusNotFound {
		return nil
	}
	if err != nil {
		return fmt.Errorf("deleting %s: %w", m.Name, err)
	}
	if !p.opts.Owner.Owns(s.machine()) {
		return fmt.Errorf("deleting %s (%s): %w", m.Name, m.ID, provider.ErrNotOwned)
	}
	return p.deleteSandbox(ctx, m)
}

func (p *Provider) deleteSandbox(ctx context.Context, m provider.Machine) error {
	header := http.Header{"X-Ascii-Confirm-Delete": {m.ID}}
	if err := p.call(ctx, http.MethodDelete, "/sandboxes/"+m.ID, nil, nil, header, nil); err != nil {
		return fmt.Errorf("deleting %s (%s): %w", m.Name, m.ID, err)
	}
	return nil
}

func (p *Provider) sandbox(ctx context.Context, id string) (sandbox, error) {
	var got struct {
		Sandbox sandbox `json:"sandbox"`
	}
	err := p.call(ctx, http.MethodGet, "/sandboxes/"+id, nil, nil, nil, &got)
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

var errNoCLI = errors.New("the boat CLI is not installed: install it from https://docs.boat.dev")

// command runs the boat CLI in its own process group, so that stopping it
// also stops the ssh it starts.
func (p *Provider) command(ctx context.Context, verb string, args ...string) *exec.Cmd {
	full := []string{verb, "--no-update"}
	if p.opts.Org != "" {
		full = append(full, "--org", p.opts.Org)
	}
	cmd := exec.CommandContext(ctx, p.opts.CLI, append(full, args...)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	}
	cmd.WaitDelay = 5 * time.Second
	return cmd
}

func (p *Provider) call(ctx context.Context, method, path string, q url.Values, body any, header http.Header, out any) error {
	if p.opts.Token == "" {
		return ErrSignedOut
	}
	if q == nil {
		q = url.Values{}
	}
	if p.opts.Org != "" && q.Get("org") == "" && method != http.MethodPost {
		q.Set("org", p.opts.Org)
	}
	u := apiURL + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, reader)
	if err != nil {
		return err
	}
	for k, vs := range header {
		req.Header[k] = vs
	}
	req.Header.Set("Authorization", "Bearer "+p.opts.Token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	data, err := p.send(req)
	if err != nil {
		return err
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("reading Boat's answer: %w", err)
	}
	return nil
}

func tail(out []byte, lines int) string {
	all := strings.Split(strings.TrimSpace(string(out)), "\n")
	return strings.Join(all[max(0, len(all)-lines):], "\n")
}
