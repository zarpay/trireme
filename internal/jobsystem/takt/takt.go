package takt

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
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
	Queued []job `json:"queued"`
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
