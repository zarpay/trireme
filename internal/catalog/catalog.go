package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/zarpay/trireme/internal/provider"
)

type Catalog struct {
	RefreshedAt time.Time                         `json:"refreshed_at"`
	Providers   map[string][]provider.MachineType `json:"providers"`
}

func Load(path string) (Catalog, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return Catalog{}, err
	}
	var c Catalog
	if err := json.Unmarshal(data, &c); err != nil {
		return Catalog{}, fmt.Errorf("reading %s: %w", path, err)
	}
	return c, nil
}

func Refresh(ctx context.Context, path string, providers []provider.Provider, now time.Time) (Catalog, error) {
	c := Catalog{RefreshedAt: now.UTC(), Providers: map[string][]provider.MachineType{}}
	for _, p := range providers {
		types, err := p.MachineTypes(ctx)
		if err != nil {
			return Catalog{}, fmt.Errorf("%s: %w", p.Name(), err)
		}
		c.Providers[p.Name()] = types
	}
	if err := write(path, c); err != nil {
		return Catalog{}, err
	}
	return c, nil
}

func write(path string, c Catalog) error {
	data, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return fmt.Errorf("encoding catalogue: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("creating cache folder: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".catalog-*.json")
	if err != nil {
		return fmt.Errorf("writing catalogue: %w", err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return fmt.Errorf("writing catalogue: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("writing catalogue: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("writing catalogue: %w", err)
	}
	return nil
}
