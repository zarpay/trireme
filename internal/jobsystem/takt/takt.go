package takt

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os/exec"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/zarpay/trireme/internal/jobsystem"
)

const (
	port          = 7743
	runTimeout    = 30 * time.Second
	enlistTimeout = 3 * time.Minute
	enlistPoll    = 2 * time.Second
	// Measured on Boat (2026-12-16): a fresh machine's system with a Takt worker holds up to 1.3 GB.
	workerMemoryMB = 1280
)

var (
	namePattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)
	joinToken   = regexp.MustCompile(`tkj_[A-Za-z0-9_-]+`)
	requeued    = regexp.MustCompile(`the (\d+) jobs? running there went back to the queue`)
)

type Runner func(ctx context.Context, args ...string) ([]byte, error)

func Command() Runner {
	return func(ctx context.Context, args ...string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(ctx, runTimeout)
		defer cancel()
		var stderr bytes.Buffer
		cmd := exec.CommandContext(ctx, "takt", args...)
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("takt %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
		}
		return out, nil
	}
}

type Adapter struct {
	run Runner
}

func New(run Runner) *Adapter {
	return &Adapter{run: run}
}

type status struct {
	Queued []struct {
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
	} `json:"queued"`
	Machines []machine `json:"machines"`
	Recent   []struct {
		Machine string    `json:"machine"`
		EndedAt time.Time `json:"ended_at"`
	} `json:"recent"`
}

type machine struct {
	Name         string    `json:"name"`
	State        string    `json:"state"`
	Online       bool      `json:"online"`
	RunningJobs  int       `json:"running_jobs"`
	OfflineSince time.Time `json:"offline_since"`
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

func (a *Adapter) Work(ctx context.Context) ([]jobsystem.Work, error) {
	s, err := a.status(ctx)
	if err != nil {
		return nil, err
	}
	work := []jobsystem.Work{}
	for _, j := range s.Queued {
		// A --here job runs only on the machine that submitted it.
		if j.Here {
			continue
		}
		traits := append([]string{}, j.Needs.Features...)
		// A container job brings its own browser.
		if j.Container != nil {
			traits = slices.DeleteFunc(traits, func(f string) bool { return f == "browser" || f == "chrome" })
		}
		work = append(work, jobsystem.Work{
			ID:           j.ID,
			Requirements: jobsystem.Requirements{Cores: max(j.Needs.Cores, neededCores(j.WaitReason)), MemoryMB: max(j.Needs.MemMB, neededMB(j.WaitReason)), Traits: traits},
			Source:       j.WorkDir,
			WaitingSince: j.CreatedAt,
			WaitsForRoom: j.WaitRoom != "",
			Reason:       j.WaitReason,
		})
	}
	return work, nil
}

var memory = regexp.MustCompile(`needs (\d+(?:\.\d+)?) (GB|MB)`)

func neededMB(reason string) int {
	most := 0.0
	for _, m := range memory.FindAllStringSubmatch(reason, -1) {
		n, err := strconv.ParseFloat(m[1], 64)
		if err != nil {
			continue
		}
		if m[2] == "GB" {
			n *= 1024
		}
		most = max(most, n)
	}
	return int(math.Ceil(most))
}

var cores = regexp.MustCompile(`needs (\d+) cores?|cores? \(needs (\d+)\)`)

func neededCores(reason string) int {
	most := 0
	for _, m := range cores.FindAllStringSubmatch(reason, -1) {
		n, err := strconv.Atoi(m[1] + m[2])
		if err != nil {
			continue
		}
		most = max(most, n)
	}
	return most
}

func (a *Adapter) Workers(ctx context.Context) ([]jobsystem.Worker, error) {
	s, err := a.status(ctx)
	if err != nil {
		return nil, err
	}
	ended := map[string]time.Time{}
	for _, r := range s.Recent {
		if r.EndedAt.After(ended[r.Machine]) {
			ended[r.Machine] = r.EndedAt
		}
	}
	workers := make([]jobsystem.Worker, 0, len(s.Machines))
	for _, m := range s.Machines {
		workers = append(workers, jobsystem.Worker{
			Name:         m.Name,
			Online:       m.Online,
			RunningJobs:  m.RunningJobs,
			OfflineSince: m.OfflineSince,
			LastJobEnded: ended[m.Name],
		})
	}
	return workers, nil
}

func (a *Adapter) CheckName(name string) error {
	if name == "local" || !namePattern.MatchString(name) {
		return fmt.Errorf("%q is not a Takt machine name: use lowercase letters, digits and -, start with a letter or digit, at most 63 characters, and not local", name)
	}
	return nil
}

func (a *Adapter) Admits(r jobsystem.Requirements, memoryMB, vcpu int) bool {
	headroom := min(max(memoryMB/20, 512), 2048)
	return r.Cores <= vcpu && r.MemoryMB <= memoryMB-workerMemoryMB-headroom
}

func (a *Adapter) CoordinatorPort() int {
	return port
}

// Enlist dials the coordinator at 127.0.0.1, which the provider's forward carries to this host.
func (a *Adapter) Enlist(ctx context.Context, name string, on jobsystem.Shell) error {
	out, err := a.run(ctx, "join-command", "--host", "127.0.0.1")
	if err != nil {
		return err
	}
	var join string
	for l := range strings.Lines(string(out)) {
		if strings.HasPrefix(l, "sh -c ") {
			join = strings.TrimSpace(l)
			break
		}
	}
	if join == "" {
		return errors.New("takt join-command printed no join line: is the coordinator running?")
	}
	if out, err := on(ctx, join+" --name "+name); err != nil {
		lines := strings.Split(strings.TrimSpace(string(out)), "\n")
		tail := strings.Join(lines[max(0, len(lines)-10):], "\n")
		return fmt.Errorf("the join line failed on %s: %w: %s", name, err, joinToken.ReplaceAllString(tail, "tkj_…"))
	}
	return a.waitReady(ctx, name)
}

func (a *Adapter) waitReady(ctx context.Context, name string) error {
	deadline := time.Now().Add(enlistTimeout)
	for {
		s, err := a.status(ctx)
		if err != nil {
			return err
		}
		i := slices.IndexFunc(s.Machines, func(m machine) bool { return m.Name == name })
		if i >= 0 && s.Machines[i].Online && s.Machines[i].State == "ready" {
			return nil
		}
		if time.Now().After(deadline) {
			state := "not joined"
			if i >= 0 {
				state = s.Machines[i].State
			}
			return fmt.Errorf("%s is %s in Takt %s after it joined", name, state, enlistTimeout)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(enlistPoll):
		}
	}
}

func (a *Adapter) Drain(ctx context.Context, name string) (int, error) {
	out, err := a.run(ctx, "machine", "set", name, "--jobs", "off")
	if err != nil {
		return 0, err
	}
	if m := requeued.FindSubmatch(out); m != nil {
		return strconv.Atoi(string(m[1]))
	}
	if bytes.Contains(out, []byte("nothing was running there")) {
		return 0, nil
	}
	return 0, fmt.Errorf("takt machine set %s --jobs off did not say what ran there: %s", name, bytes.TrimSpace(out))
}

func (a *Adapter) Undrain(ctx context.Context, name string) error {
	_, err := a.run(ctx, "machine", "set", name, "--jobs", "on")
	return err
}

func (a *Adapter) Retire(ctx context.Context, name string) error {
	_, err := a.run(ctx, "remove", name)
	return err
}
