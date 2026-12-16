package provider

import "context"

type MachineType struct {
	Name      string   `json:"name"`
	VCPU      int      `json:"vcpu"`
	MemoryGB  int      `json:"memory_gb"`
	HourlyUSD float64  `json:"hourly_usd"`
	Traits    []string `json:"traits"`
	Available bool     `json:"available"`
	Reason    string   `json:"reason,omitempty"`
}

type Provider interface {
	Name() string
	MachineTypes(ctx context.Context) ([]MachineType, error)
}
