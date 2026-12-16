package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"github.com/BurntSushi/toml"
)

const (
	DefaultMaxMachines = 3
	DefaultName        = "trireme-{{user}}-{{rand}}"
)

type Config struct {
	Providers Providers `toml:"providers"`
	Machines  Machines  `toml:"machines"`
}

type Machines struct {
	Max  int    `toml:"max"`
	Name string `toml:"name"`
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
	c := Config{Machines: Machines{Max: DefaultMaxMachines, Name: DefaultName}}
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
