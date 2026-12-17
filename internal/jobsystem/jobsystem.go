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
	WaitsForRoom bool
	Reason       string
}

type Worker struct {
	Name         string
	Online       bool
	RunningJobs  int
	OfflineSince time.Time
	LastJobEnded time.Time
}

type Shell func(ctx context.Context, script string) ([]byte, error)

type Adapter interface {
	Work(ctx context.Context) ([]Work, error)
	Workers(ctx context.Context) ([]Worker, error)
	Admits(r Requirements, memoryMB, vcpu int) bool
	CheckName(name string) error
	CoordinatorPort() int
	// Enlist returns once the job system can give the worker work.
	Enlist(ctx context.Context, name string, on Shell) error
	// Drain returns how many running jobs went back to the queue.
	Drain(ctx context.Context, name string) (int, error)
	Undrain(ctx context.Context, name string) error
	Retire(ctx context.Context, name string) error
}
