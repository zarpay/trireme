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
	Online      bool
	RunningJobs int
	// OfflineSince is when the job system lost the worker. Zero while it
	// is online.
	OfflineSince time.Time
	// LastJobEnded is when the last job the job system remembers on this
	// worker ended. Zero means none it remembers.
	LastJobEnded time.Time
}

// Shell runs a script on a machine and returns what it printed.
type Shell func(ctx context.Context, script string) ([]byte, error)

type Adapter interface {
	// Check says why the job system no longer runs a version Trireme
	// supports. Trireme acts on it only while Check passes.
	Check(ctx context.Context) error
	Work(ctx context.Context) ([]Work, error)
	Workers(ctx context.Context) ([]Worker, error)
	// Admits says whether work with r would start on a fresh machine with
	// this much memory, as its system sees it, and this many vCPUs.
	Admits(r Requirements, memoryMB, vcpu int) bool
	// CheckName says why the job system would refuse a worker name.
	CheckName(name string) error
	// CoordinatorPort is the port on this host that workers dial.
	CoordinatorPort() int
	// Enlist joins the machine as a worker named name, and returns once the
	// job system can give it work.
	Enlist(ctx context.Context, name string, on Shell) error
	// Drain stops the job system from giving the worker work, and returns
	// how many jobs were running there. Those jobs go back to the queue.
	Drain(ctx context.Context, name string) (int, error)
	// Undrain lets a drained worker take work again.
	Undrain(ctx context.Context, name string) error
	Retire(ctx context.Context, name string) error
}
