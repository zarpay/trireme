package provider

import (
	"context"
	"errors"
)

const (
	LabelUser = "trireme.user"
	LabelHost = "trireme.host"
)

var ErrNotOwned = errors.New("the machine lacks this Trireme's trireme.user and trireme.host labels")

type MachineType struct {
	Name      string   `json:"name"`
	VCPU      int      `json:"vcpu"`
	MemoryGB  int      `json:"memory_gb"`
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
	State  string
	Labels map[string]string
}

// Owned says whether m carries both labels of the Trireme that runs as user
// on host. Trireme acts only on machines it owns.
func Owned(m Machine, user, host string) bool {
	u, okUser := m.Labels[LabelUser]
	h, okHost := m.Labels[LabelHost]
	return okUser && okHost && u == user && h == host
}

type Provider interface {
	Name() string
	MachineTypes(ctx context.Context) ([]MachineType, error)
	// Launch starts a machine and returns once commands run on it. On an
	// error, a Machine with an ID is one that exists and must be deleted.
	Launch(ctx context.Context, spec Spec) (Machine, error)
	List(ctx context.Context, labels map[string]string) ([]Machine, error)
	HasName(ctx context.Context, name string) (bool, error)
	Delete(ctx context.Context, m Machine) error
	Run(ctx context.Context, m Machine, script string) ([]byte, error)
	// Connect lets the machine reach the coordinator's port on this host,
	// and keeps that link up until ctx ends or Disconnect.
	Connect(ctx context.Context, m Machine, port int) error
	Disconnect(m Machine)
}
