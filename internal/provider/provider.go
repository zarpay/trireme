package provider

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"
)

const (
	LabelUser     = "trireme.user"
	LabelHost     = "trireme.host"
	LabelInstance = "trireme.instance"
)

var ErrNotOwned = errors.New("the machine lacks this Trireme's trireme.user, trireme.host and trireme.instance labels")

type MachineType struct {
	Name string `json:"name"`
	VCPU int    `json:"vcpu"`
	// MemoryMB is the memory the machine's system sees, which can be less
	// than the provider's nominal size.
	MemoryMB  int      `json:"memory_mb"`
	HourlyUSD float64  `json:"hourly_usd"`
	Traits    []string `json:"traits"`
	Available bool     `json:"available"`
	Reason    string   `json:"reason,omitempty"`
}

// Spec is what to launch. An empty Image means the provider's base image.
type Spec struct {
	Type   string
	Name   string
	Image  string
	Labels map[string]string
}

type Machine struct {
	ID     string
	Name   string
	Type   string
	Labels map[string]string
}

// Owner is one Trireme. Its machines carry its three labels. Two Triremes
// can share a user and a host name, as containers or machines from one
// snapshot do, so only Instance tells them apart.
type Owner struct {
	User     string
	Host     string
	Instance string
}

func (o Owner) Labels() map[string]string {
	return map[string]string{LabelUser: o.User, LabelHost: o.Host, LabelInstance: o.Instance}
}

// Owns says whether m carries all of o's labels. Trireme acts only on
// machines it owns.
func (o Owner) Owns(m Machine) bool {
	if o.Instance == "" {
		return false
	}
	for k, v := range o.Labels() {
		if got, ok := m.Labels[k]; !ok || got != v {
			return false
		}
	}
	return true
}

// Setup is what every provider gets from the Trireme that opens it.
type Setup struct {
	Client *http.Client
	Owner  Owner
	Log    io.Writer
}

type Provider interface {
	Name() string
	MachineTypes(ctx context.Context) ([]MachineType, error)
	// Launch starts a machine and returns once commands run on it. On an
	// error, a Machine with an ID is one that exists and must be deleted.
	Launch(ctx context.Context, spec Spec) (Machine, error)
	List(ctx context.Context, labels map[string]string) ([]Machine, error)
	// Alive asks the provider about m by its id. False means the machine
	// is gone or stopped for good; a listing can miss a machine that runs.
	Alive(ctx context.Context, m Machine) (bool, error)
	// KeepAlive moves the time at which the provider stops m on its own to
	// ttl from now. That stop is the safety net for a machine whose
	// Trireme died, so it must not come while Trireme still runs.
	KeepAlive(ctx context.Context, m Machine, ttl time.Duration) error
	HasName(ctx context.Context, name string) (bool, error)
	// Delete leaves the forward that Connect started: Disconnect stops it.
	Delete(ctx context.Context, m Machine) error
	Run(ctx context.Context, m Machine, script string) ([]byte, error)
	// Connect lets the machine reach the coordinator's port on this host,
	// and keeps that link up until Disconnect. ctx bounds only the wait for
	// the machine to reach the port.
	Connect(ctx context.Context, m Machine, port int) error
	Disconnect(m Machine)
}
