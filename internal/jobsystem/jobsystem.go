package jobsystem

import (
	"context"
	"time"
)

type Requirements struct {
	Cores    int
	MemoryMB int
	Traits   []string
}

type Work struct {
	ID           string
	Requirements Requirements
	Source       string
	WaitingSince time.Time
	// WaitsForRoom says the job system holds the work only because its
	// workers lack room. False also means the job system did not say.
	WaitsForRoom bool
	// Reason is why the work waits, in the job system's own words.
	Reason string
}

type Worker struct {
	Name        string
	State       string
	Online      bool
	RunningJobs int
}

// Shell runs a script on a machine and returns what it printed.
type Shell func(ctx context.Context, script string) ([]byte, error)

type Adapter interface {
	Work(ctx context.Context) ([]Work, error)
	Workers(ctx context.Context) ([]Worker, error)
	// CheckName says why the job system would refuse a worker name.
	CheckName(name string) error
	// CoordinatorPort is the port on this host that workers dial.
	CoordinatorPort() int
	// Enlist joins the machine as a worker named name, and returns once the
	// job system can give it work.
	Enlist(ctx context.Context, name string, on Shell) error
	Retire(ctx context.Context, name string) error
}
