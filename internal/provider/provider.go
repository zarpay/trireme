package provider

import (
	"context"
	"errors"
	"io"
	"net/http"
	"time"
)

var ErrNotOwned = errors.New("the machine lacks this Trireme's trireme.user, trireme.host and trireme.instance labels")

type MachineType struct {
	Name      string   `json:"name"`
	VCPU      int      `json:"vcpu"`
	MemoryMB  int      `json:"memory_mb"`
	HourlyUSD float64  `json:"hourly_usd"`
	Traits    []string `json:"traits"`
	Available bool     `json:"available"`
	Reason    string   `json:"reason,omitempty"`
}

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

type Owner struct {
	User     string
	Host     string
	Instance string
}

func (o Owner) Labels() map[string]string {
	return map[string]string{"trireme.user": o.User, "trireme.host": o.Host, "trireme.instance": o.Instance}
}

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

type Setup struct {
	Client *http.Client
	Owner  Owner
	Log    io.Writer
}

type Provider interface {
	Name() string
	MachineTypes(ctx context.Context) ([]MachineType, error)
	// Launch returns a Machine with an ID on error when the machine exists and must be deleted.
	Launch(ctx context.Context, spec Spec) (Machine, error)
	List(ctx context.Context, labels map[string]string) ([]Machine, error)
	Alive(ctx context.Context, m Machine) (bool, error)
	KeepAlive(ctx context.Context, m Machine, ttl time.Duration) error
	HasName(ctx context.Context, name string) (bool, error)
	Delete(ctx context.Context, m Machine) error
	Run(ctx context.Context, m Machine, script string) ([]byte, error)
	// Connect keeps a forward from the machine to port on this host until Disconnect; ctx bounds only the first wait.
	Connect(ctx context.Context, m Machine, port int) error
	Disconnect(m Machine)
}
