package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

const (
	DefaultMaxMachines     = 3
	DefaultName            = "trireme-{{user}}-{{rand}}"
	DefaultRetireIdleAfter = time.Hour
)

type Config struct {
	Providers Providers `toml:"providers"`
	Machines  Machines  `toml:"machines"`
}

type Machines struct {
	Max             int           `toml:"max"`
	Min             int           `toml:"min"`
	Name            string        `toml:"name"`
	RetireIdleAfter time.Duration `toml:"retire_idle_after"`
}

type Providers struct {
	Boat *Boat `toml:"boat"`
}

type Boat struct {
	Org         string `toml:"org"`
	Environment string `toml:"environment"`
}

func Home() string {
	return xdgDir("XDG_CONFIG_HOME", ".config")
}

func UserPath() string {
	return filepath.Join(Home(), "trireme", "config.toml")
}

func CachePath(name string) string {
	return filepath.Join(xdgDir("XDG_CACHE_HOME", ".cache"), "trireme", name)
}

func StatePath(name string) string {
	return filepath.Join(xdgDir("XDG_STATE_HOME", filepath.Join(".local", "state")), "trireme", name)
}

func Load(path string) (Config, error) {
	c := Config{Machines: Machines{Max: DefaultMaxMachines, Name: DefaultName, RetireIdleAfter: DefaultRetireIdleAfter}}
	meta, err := toml.DecodeFile(path, &c)
	if errors.Is(err, fs.ErrNotExist) {
		return Config{}, fmt.Errorf("no config at %s: add a [providers.boat] section", path)
	}
	if err != nil {
		return Config{}, fmt.Errorf("reading %s: %w", path, err)
	}
	if undecoded := meta.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, 0, len(undecoded))
		for _, k := range undecoded {
			keys = append(keys, k.String())
		}
		return Config{}, fmt.Errorf("reading %s: unknown settings %s", path, strings.Join(keys, ", "))
	}
	if c.Machines.Max < 0 {
		return Config{}, fmt.Errorf("reading %s: machines.max is %d, it must be 0 or more", path, c.Machines.Max)
	}
	if c.Machines.Min < 0 || c.Machines.Min > c.Machines.Max {
		return Config{}, fmt.Errorf("reading %s: machines.min is %d, it must be between 0 and machines.max = %d", path, c.Machines.Min, c.Machines.Max)
	}
	if c.Machines.RetireIdleAfter <= 0 {
		return Config{}, fmt.Errorf("reading %s: machines.retire_idle_after is %s, it must be more than 0, such as \"60m\"", path, c.Machines.RetireIdleAfter)
	}
	return c, nil
}

func xdgDir(env, fallback string) string {
	if dir := os.Getenv(env); dir != "" {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return fallback
	}
	return filepath.Join(home, fallback)
}
