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
	"strconv"
	"strings"
	"time"

	"github.com/zarpay/trireme/internal/jobsystem"
)

var (
	TestedVersions            = []string{"0.1.6", "0.2.0"}
	TestedCoordinatorVersions = []string{"0.1.2", "0.2.0"}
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
	version, coordinator, err := supported(ctx, run)
	if err != nil {
		return nil, err
	}
	return &Adapter{run: run, Version: version, CoordinatorVersion: coordinator}, nil
}

// Check says why Takt or its coordinator no longer runs a tested version,
// as after an upgrade while Trireme runs.
func (a *Adapter) Check(ctx context.Context) error {
	_, _, err := supported(ctx, a.run)
	return err
}

func supported(ctx context.Context, run Runner) (version, coordinator string, err error) {
	out, err := run(ctx, "version", "--json")
	if err != nil {
		return "", "", err
	}
	var v struct {
		Version     string `json:"version"`
		Coordinator *struct {
			Version string `json:"version"`
		} `json:"coordinator"`
	}
	if err := json.Unmarshal(out, &v); err != nil {
		return "", "", fmt.Errorf("reading takt version: %w", err)
	}
	if !slices.Contains(TestedVersions, v.Version) {
		return "", "", fmt.Errorf("takt %s is not supported: Trireme is tested with takt %s", v.Version, strings.Join(TestedVersions, ", "))
	}
	if v.Coordinator == nil || v.Coordinator.Version == "" {
		return "", "", fmt.Errorf("takt %s reached no coordinator: is it running?", v.Version)
	}
	if !slices.Contains(TestedCoordinatorVersions, v.Coordinator.Version) {
		return "", "", fmt.Errorf("the Takt coordinator runs %s, which is not supported: Trireme is tested with coordinators on %s", v.Coordinator.Version, strings.Join(TestedCoordinatorVersions, ", "))
	}
	return v.Version, v.Coordinator.Version, nil
}

type status struct {
	Queued   []job     `json:"queued"`
	Machines []machine `json:"machines"`
	Recent   []ran     `json:"recent"`
}

type ran struct {
	Machine *string   `json:"machine"`
	EndedAt time.Time `json:"ended_at"`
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

// CheckName applies Takt's rule for machine names.
func (a *Adapter) CheckName(name string) error {
	if name == "local" || !namePattern.MatchString(name) {
		return fmt.Errorf("%q is not a Takt machine name: use lowercase letters, digits and -, start with a letter or digit, at most 63 characters, and not local", name)
	}
	return nil
}

// Measured on Boat's small, default and large types (2026-12-16): the system
// with a Takt worker holds up to 1.3 GB on a fresh machine.
const workerMemoryMB = 1280

// Admits applies Takt's rule for starting a job: the free memory must cover
// the job plus a headroom Takt keeps for the system, 5% of the machine's
// memory, at least 512 MB and at most 2 GB.
func (a *Adapter) Admits(r jobsystem.Requirements, memoryMB, vcpu int) bool {
	headroom := min(max(memoryMB/20, 512), 2048)
	return r.Cores <= vcpu && r.MemoryMB <= memoryMB-workerMemoryMB-headroom
}

func (a *Adapter) CoordinatorPort() int {
	return Port
}

type machine struct {
	Name         string    `json:"name"`
	State        string    `json:"state"`
	Online       bool      `json:"online"`
	RunningJobs  int       `json:"running_jobs"`
	OfflineSince time.Time `json:"offline_since"`
}

func (a *Adapter) Workers(ctx context.Context) ([]jobsystem.Worker, error) {
	s, err := a.status(ctx)
	if err != nil {
		return nil, err
	}
	ended := map[string]time.Time{}
	for _, r := range s.Recent {
		if r.Machine != nil && r.EndedAt.After(ended[*r.Machine]) {
			ended[*r.Machine] = r.EndedAt
		}
	}
	workers := make([]jobsystem.Worker, 0, len(s.Machines))
	for _, m := range s.Machines {
		w := jobsystem.Worker{Name: m.Name, Online: m.Online, RunningJobs: m.RunningJobs, LastJobEnded: ended[m.Name]}
		if !m.Online {
			w.OfflineSince = m.OfflineSince
		}
		workers = append(workers, w)
	}
	return workers, nil
}

// Enlist runs Takt's join line on the machine. The line dials the
// coordinator at 127.0.0.1, which the provider's forward carries to this host.
func (a *Adapter) Enlist(ctx context.Context, name string, on jobsystem.Shell) error {
	if err := a.CheckName(name); err != nil {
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
		s, err := a.status(ctx)
		if err != nil {
			return err
		}
		state := "not joined"
		for _, m := range s.Machines {
			if m.Name == name {
				state = m.State
				if m.Online && m.State == "ready" {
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

var requeued = regexp.MustCompile(`the (\d+) jobs? running there went back to the queue`)

// Drain turns jobs off for the machine. Takt then sends the jobs running
// there back to the queue, and says how many in words only.
func (a *Adapter) Drain(ctx context.Context, name string) (int, error) {
	out, err := a.run(ctx, "machine", "set", name, "--jobs", "off")
	if err != nil {
		return 0, err
	}
	if strings.Contains(string(out), "nothing was running there") {
		return 0, nil
	}
	if m := requeued.FindSubmatch(out); m != nil {
		return strconv.Atoi(string(m[1]))
	}
	return 0, fmt.Errorf("takt machine set %s --jobs off did not say what ran there: %s", name, strings.TrimSpace(string(out)))
}

func (a *Adapter) Undrain(ctx context.Context, name string) error {
	_, err := a.run(ctx, "machine", "set", name, "--jobs", "on")
	return err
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
