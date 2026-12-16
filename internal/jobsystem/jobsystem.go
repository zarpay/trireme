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

type Adapter interface {
	Work(ctx context.Context) ([]Work, error)
}
