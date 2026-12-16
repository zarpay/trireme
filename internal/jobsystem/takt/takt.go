package takt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/zarpay/trireme/internal/jobsystem"
)

var (
	TestedVersions            = []string{"0.1.6"}
	TestedCoordinatorVersions = []string{"0.1.2"}
)

type Runner func(ctx context.Context, args ...string) ([]byte, error)

func Command(bin string) Runner {
	return func(ctx context.Context, args ...string) ([]byte, error) {
		var stderr bytes.Buffer
		cmd := exec.CommandContext(ctx, bin, args...)
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("takt %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
		}
		return out, nil
	}
}

type Adapter struct {
	run                Runner
	Version            string
	CoordinatorVersion string
}

func New(ctx context.Context, run Runner) (*Adapter, error) {
	out, err := run(ctx, "version", "--json")
	if err != nil {
		return nil, err
	}
	var v struct {
		Version     string `json:"version"`
		Coordinator *struct {
			Version string `json:"version"`
		} `json:"coordinator"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return nil, fmt.Errorf("reading takt version: %w", err)
	}
	if !slices.Contains(TestedVersions, v.Version) {
		return nil, fmt.Errorf("takt %s is not supported: Trireme is tested with takt %s", v.Version, strings.Join(TestedVersions, ", "))
	}
	if v.Coordinator == nil || v.Coordinator.Version == "" {
		return nil, fmt.Errorf("takt %s reached no coordinator: is it running?", v.Version)
	}
	if !slices.Contains(TestedCoordinatorVersions, v.Coordinator.Version) {
		return nil, fmt.Errorf("the Takt coordinator runs %s, which is not supported: Trireme is tested with coordinators on %s", v.Coordinator.Version, strings.Join(TestedCoordinatorVersions, ", "))
	}
	return &Adapter{run: run, Version: v.Version, CoordinatorVersion: v.Coordinator.Version}, nil
}

type status struct {
	Queued   []job     `json:"queued"`
	Machines []machine `json:"machines"`
}

type job struct {
	ID         string    `json:"id"`
	WorkDir    string    `json:"work_dir"`
	Here       bool      `json:"here"`
	Container  *struct{} `json:"container"`
	CreatedAt  time.Time `json:"created_at"`
	WaitReason string    `json:"wait_reason"`
	WaitRoom   string    `json:"wait_room"`
	Needs      struct {
		Cores    int      `json:"cores"`
		MemMB    int      `json:"mem_mb"`
		Features []string `json:"features"`
	} `json:"needs"`
}

func (a *Adapter) status(ctx context.Context) (status, error) {
	out, err := a.run(ctx, "status", "--json")
	if err != nil {
		return status{}, err
	}
	var s status
	if err := json.Unmarshal(out, &s); err != nil {
		return status{}, fmt.Errorf("reading takt status: %w", err)
	}
	return s, nil
}

// Work leaves out --here jobs: they run only on the machine that submitted
// them, so no new machine can take them. Takt sets wait_room only when
// several machines could run a job that asked for no features, and only room
// holds it there.
func (a *Adapter) Work(ctx context.Context) ([]jobsystem.Work, error) {
	s, err := a.status(ctx)
	if err != nil {
		return nil, err
	}
	work := []jobsystem.Work{}
	for _, j := range s.Queued {
		if j.Here {
			continue
		}
		work = append(work, jobsystem.Work{
			ID: j.ID,
			Requirements: jobsystem.Requirements{
				Cores:    j.Needs.Cores,
				MemoryMB: j.Needs.MemMB,
				Traits:   hostTraits(j),
			},
			Source:       j.WorkDir,
			WaitingSince: j.CreatedAt,
			WaitsForRoom: j.WaitRoom != "",
			Reason:       j.WaitReason,
		})
	}
	return work, nil
}

// A container job brings its own browser in its image, so Takt does not ask
// the host for one.
func hostTraits(j job) []string {
	traits := []string{}
	for _, f := range j.Needs.Features {
		if j.Container != nil && (f == "browser" || f == "chrome") {
			continue
		}
		traits = append(traits, f)
	}
	return traits
}

// Port is where the coordinator listens for workers.
const Port = 7743

const (
	enlistTimeout = 3 * time.Minute
	enlistPoll    = 2 * time.Second
)

var (
	namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	tokens      = regexp.MustCompile(`tkj_[A-Za-z0-9_-]+`)
)

// ValidName applies Takt's rule for machine names.
func ValidName(name string) error {
	if name == "local" || !namePattern.MatchString(name) {
		return fmt.Errorf("%q is not a Takt machine name: use lowercase letters, digits and -, start with a letter or digit, at most 63 characters, and not local", name)
	}
	return nil
}

func (a *Adapter) CheckName(name string) error {
	return ValidName(name)
}

func (a *Adapter) CoordinatorPort() int {
	return Port
}

type machine struct {
	Name        string `json:"name"`
	State       string `json:"state"`
	Online      bool   `json:"online"`
	RunningJobs int    `json:"running_jobs"`
}

func (a *Adapter) Workers(ctx context.Context) ([]jobsystem.Worker, error) {
	s, err := a.status(ctx)
	if err != nil {
		return nil, err
	}
	workers := make([]jobsystem.Worker, 0, len(s.Machines))
	for _, m := range s.Machines {
		workers = append(workers, jobsystem.Worker{Name: m.Name, State: m.State, Online: m.Online, RunningJobs: m.RunningJobs})
	}
	return workers, nil
}

// Enlist runs Takt's join line on the machine. The line dials the
// coordinator at 127.0.0.1, which the provider's forward carries to this host.
func (a *Adapter) Enlist(ctx context.Context, name string, on jobsystem.Shell) error {
	if err := ValidName(name); err != nil {
		return err
	}
	out, err := a.run(ctx, "join-command", "--host", "127.0.0.1")
	if err != nil {
		return err
	}
	line := ""
	for l := range strings.Lines(string(out)) {
		if strings.HasPrefix(l, "sh -c ") {
			line = strings.TrimSpace(l)
			break
		}
	}
	if line == "" {
		return errors.New("takt join-command printed no join line: is the coordinator running?")
	}
	if out, err := on(ctx, line+" --name "+name); err != nil {
		return fmt.Errorf("the join line failed on %s: %w: %s", name, err, lastLines(out, 10))
	}

	deadline := time.Now().Add(enlistTimeout)
	for {
		workers, err := a.Workers(ctx)
		if err != nil {
			return err
		}
		state := "not joined"
		for _, w := range workers {
			if w.Name == name {
				state = w.State
				if w.Online && w.State == "ready" {
					return nil
				}
			}
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%s is %s in Takt %s after it joined", name, state, enlistTimeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(enlistPoll):
		}
	}
}

func (a *Adapter) Retire(ctx context.Context, name string) error {
	_, err := a.run(ctx, "remove", name)
	return err
}

// lastLines keeps the end of a command's output, without Takt's join tokens.
func lastLines(out []byte, n int) string {
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	return tokens.ReplaceAllString(strings.Join(lines[max(0, len(lines)-n):], "\n"), "tkj_…")
}
