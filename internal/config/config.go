package config

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
)

const (
	DefaultMaxMachines     = 3
	DefaultName            = "trireme-{{user}}-{{rand}}"
	DefaultRetireIdleAfter = time.Hour

	SystemPath  = "/etc/trireme/config.toml"
	ProjectFile = "trireme.toml"
	LocalFile   = "trireme.local.toml"
)

type Config struct {
	Providers Providers
	Machines  Machines
	// Files are the files that set values, outermost first.
	Files []string
}

type Machines struct {
	Max             int
	Min             int
	Name            string
	RetireIdleAfter time.Duration
}

type Providers struct {
	Boat *Boat
}

type Boat struct {
	Org         string
	Environment string
	// Image is the snapshot machines launch from. Empty means Boat's base image.
	Image string
	// Provision is a script that runs on each machine before it enlists.
	Provision string
}

// Machine is what a provider needs to launch and prepare one machine for
// some work. Machines with the same Key serve the same work.
type Machine struct {
	Provider  string
	Image     string
	Provision string
}

// Machine gives the machine config of a provider, if this config has it.
func (c Config) Machine(provider string) (Machine, bool) {
	if provider == "boat" && c.Providers.Boat != nil {
		return Machine{Provider: provider, Image: c.Providers.Boat.Image, Provision: c.Providers.Boat.Provision}, true
	}
	return Machine{}, false
}

// Source names the deepest file that set a value.
func (c Config) Source() string {
	if len(c.Files) == 0 {
		return ""
	}
	return c.Files[len(c.Files)-1]
}

func (m Machine) Key() string {
	sum := sha256.Sum256([]byte(m.Provider + "\x00" + m.Image + "\x00" + m.Provision))
	return hex.EncodeToString(sum[:6])
}

type MachineValues struct {
	Name, Provider, Type string
}

// Render fills in the {{machine.*}} templates, which only a launch knows.
func (m Machine) Render(v MachineValues) Machine {
	values := map[string]string{"machine.name": v.Name, "machine.provider": v.Provider, "machine.type": v.Type}
	fill := func(s string) string {
		return placeholder.ReplaceAllStringFunc(s, func(match string) string {
			if value, ok := values[placeholder.FindStringSubmatch(match)[1]]; ok {
				return value
			}
			return match
		})
	}
	m.Image = fill(m.Image)
	m.Provision = fill(m.Provision)
	return m
}

// Layers are where config comes from. Deeper layers win: the system file,
// the user file, the project files found from a work item's folder, then
// TRIREME_* variables.
type Layers struct {
	System string
	User   string
	// Env lists the environment as os.Environ does. It gives the TRIREME_*
	// layer and {{env.NAME}}.
	Env func() []string
}

func Default() Layers {
	return Layers{System: SystemPath, User: UserPath(), Env: os.Environ}
}

// Resolve merges the layers for work submitted from workDir. Without a
// readable workDir, only the system, user and environment layers count.
func (l Layers) Resolve(workDir string) (Config, error) {
	c := Config{Machines: Machines{Max: DefaultMaxMachines, Name: DefaultName, RetireIdleAfter: DefaultRetireIdleAfter}, Files: []string{}}
	env := environment(l.Env)
	for _, path := range []string{l.System, l.User} {
		if err := c.mergeFile(path, false, env); err != nil {
			return Config{}, err
		}
	}
	for _, path := range projectFiles(workDir) {
		if err := c.mergeFile(path, true, env); err != nil {
			return Config{}, err
		}
	}
	envLayer, err := fromEnv(env)
	if err != nil {
		return Config{}, err
	}
	c.merge(envLayer)
	if c.Providers.Boat == nil {
		return Config{}, fmt.Errorf("no providers: add a [providers.boat] section to %s", l.User)
	}
	if c.Machines.Min > c.Machines.Max {
		return Config{}, fmt.Errorf("machines.min is %d, it must be at most machines.max = %d", c.Machines.Min, c.Machines.Max)
	}
	return c, nil
}

type layer struct {
	Providers struct {
		Boat *boatLayer `toml:"boat"`
	} `toml:"providers"`
	Machines struct {
		Max             *int           `toml:"max"`
		Min             *int           `toml:"min"`
		Name            *string        `toml:"name"`
		RetireIdleAfter *time.Duration `toml:"retire_idle_after"`
	} `toml:"machines"`
}

type boatLayer struct {
	Org         *string `toml:"org"`
	Environment *string `toml:"environment"`
	Image       *string `toml:"image"`
	Provision   *string `toml:"provision"`
}

func (c *Config) mergeFile(path string, project bool, env map[string]string) error {
	if path == "" {
		return nil
	}
	var l layer
	meta, err := toml.DecodeFile(path, &l)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading %s: %w", path, err)
	}
	if undecoded := meta.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, 0, len(undecoded))
		for _, k := range undecoded {
			keys = append(keys, k.String())
		}
		return fmt.Errorf("reading %s: unknown settings %s", path, strings.Join(keys, ", "))
	}
	if err := l.validate(path); err != nil {
		return err
	}
	if project && l.Providers.Boat != nil && (l.Providers.Boat.Org != nil || l.Providers.Boat.Environment != nil) {
		return fmt.Errorf("reading %s: set providers.boat.org and environment in the user config or TRIREME_* variables, not in a project", path)
	}
	if project && (l.Machines.Min != nil || l.Machines.RetireIdleAfter != nil) {
		return fmt.Errorf("reading %s: machines.min and retire_idle_after are for the whole pool: set them in the user config or TRIREME_* variables, not in a project", path)
	}
	if err := l.expand(filepath.Dir(path), env); err != nil {
		return fmt.Errorf("reading %s: %w", path, err)
	}
	c.merge(l)
	c.Files = append(c.Files, path)
	return nil
}

func (c *Config) merge(l layer) {
	set(&c.Machines.Max, l.Machines.Max)
	set(&c.Machines.Min, l.Machines.Min)
	set(&c.Machines.Name, l.Machines.Name)
	set(&c.Machines.RetireIdleAfter, l.Machines.RetireIdleAfter)
	b := l.Providers.Boat
	if b == nil {
		return
	}
	if c.Providers.Boat == nil {
		c.Providers.Boat = &Boat{}
	}
	set(&c.Providers.Boat.Org, b.Org)
	set(&c.Providers.Boat.Environment, b.Environment)
	set(&c.Providers.Boat.Image, b.Image)
	set(&c.Providers.Boat.Provision, b.Provision)
}

func set[T any](dst *T, src *T) {
	if src != nil {
		*dst = *src
	}
}

// projectFiles lists the project files from the root down to workDir, each
// trireme.local.toml after the trireme.toml beside it.
func projectFiles(workDir string) []string {
	if !filepath.IsAbs(workDir) {
		return []string{}
	}
	if info, err := os.Stat(workDir); err != nil || !info.IsDir() {
		return []string{}
	}
	files := []string{}
	for dir := filepath.Clean(workDir); ; dir = filepath.Dir(dir) {
		for _, name := range []string{LocalFile, ProjectFile} {
			path := filepath.Join(dir, name)
			if _, err := os.Stat(path); err == nil {
				files = append(files, path)
			}
		}
		if dir == filepath.Dir(dir) {
			break
		}
	}
	slices.Reverse(files)
	return files
}

var placeholder = regexp.MustCompile(`\{\{\s*([a-z_]+(?:\.[A-Za-z_][A-Za-z0-9_]*)?)\s*\}\}`)

var nameValues = []string{"user", "host", "seq", "provider", "type", "rand"}

// expand fills in {{config_root}} and {{env.NAME}}. It keeps the templates
// that only a launch can fill: {{machine.*}} in image and provision, and
// the name values in machines.name.
func (l *layer) expand(root string, env map[string]string) error {
	if l.Machines.Name != nil {
		if err := expandValue("machines.name", l.Machines.Name, root, env, nameValues); err != nil {
			return err
		}
	}
	b := l.Providers.Boat
	if b == nil {
		return nil
	}
	machine := []string{"machine.name", "machine.provider", "machine.type"}
	for _, v := range []struct {
		key   string
		value *string
		keep  []string
	}{
		{"providers.boat.org", b.Org, nil},
		{"providers.boat.environment", b.Environment, nil},
		{"providers.boat.image", b.Image, machine},
		{"providers.boat.provision", b.Provision, machine},
	} {
		if err := expandValue(v.key, v.value, root, env, v.keep); err != nil {
			return err
		}
	}
	return nil
}

func expandValue(key string, value *string, root string, env map[string]string, keep []string) error {
	if value == nil {
		return nil
	}
	var problem error
	*value = placeholder.ReplaceAllStringFunc(*value, func(match string) string {
		name := placeholder.FindStringSubmatch(match)[1]
		switch {
		case slices.Contains(keep, name):
			return match
		case name == "config_root" && root != "":
			return root
		case name == "config_root":
			problem = fmt.Errorf("%s uses {{config_root}}, but a variable has no folder", key)
		case strings.HasPrefix(name, "env."):
			if v, ok := env[strings.TrimPrefix(name, "env.")]; ok {
				return v
			}
			problem = fmt.Errorf("%s uses %s, but %s is not set", key, match, strings.TrimPrefix(name, "env."))
		default:
			problem = fmt.Errorf("%s uses %s, an unknown template; %s knows %s", key, match, key, known(keep))
		}
		return match
	})
	return problem
}

func known(keep []string) string {
	all := []string{"{{config_root}}", "{{env.NAME}}"}
	for _, k := range keep {
		all = append(all, "{{"+k+"}}")
	}
	return strings.Join(all, ", ")
}

// envKeys maps each TRIREME_* variable to the setting it overrides.
var envKeys = map[string]func(*layer, string) error{
	"TRIREME_MACHINES_MAX": func(l *layer, v string) error {
		n, err := strconv.Atoi(v)
		if err != nil {
			return fmt.Errorf("TRIREME_MACHINES_MAX is %q, it must be a whole number", v)
		}
		l.Machines.Max = &n
		return nil
	},
	"TRIREME_MACHINES_MIN": func(l *layer, v string) error {
		n, err := strconv.Atoi(v)
		if err != nil {
			return fmt.Errorf("TRIREME_MACHINES_MIN is %q, it must be a whole number", v)
		}
		l.Machines.Min = &n
		return nil
	},
	"TRIREME_MACHINES_RETIRE_IDLE_AFTER": func(l *layer, v string) error {
		d, err := time.ParseDuration(v)
		if err != nil {
			return fmt.Errorf("TRIREME_MACHINES_RETIRE_IDLE_AFTER is %q, it must be a duration such as 60m", v)
		}
		l.Machines.RetireIdleAfter = &d
		return nil
	},
	"TRIREME_MACHINES_NAME":              func(l *layer, v string) error { l.Machines.Name = &v; return nil },
	"TRIREME_PROVIDERS_BOAT_ORG":         func(l *layer, v string) error { l.boat().Org = &v; return nil },
	"TRIREME_PROVIDERS_BOAT_ENVIRONMENT": func(l *layer, v string) error { l.boat().Environment = &v; return nil },
	"TRIREME_PROVIDERS_BOAT_IMAGE":       func(l *layer, v string) error { l.boat().Image = &v; return nil },
	"TRIREME_PROVIDERS_BOAT_PROVISION":   func(l *layer, v string) error { l.boat().Provision = &v; return nil },
}

func (l *layer) boat() *boatLayer {
	if l.Providers.Boat == nil {
		l.Providers.Boat = &boatLayer{}
	}
	return l.Providers.Boat
}

func fromEnv(env map[string]string) (layer, error) {
	var l layer
	for _, name := range slices.Sorted(maps.Keys(envKeys)) {
		v, ok := env[name]
		if !ok {
			continue
		}
		if err := envKeys[name](&l, v); err != nil {
			return layer{}, err
		}
	}
	if err := l.validate("TRIREME_* variables"); err != nil {
		return layer{}, err
	}
	if err := l.expand("", env); err != nil {
		return layer{}, fmt.Errorf("reading TRIREME_* variables: %w", err)
	}
	return l, nil
}

func (l layer) validate(source string) error {
	if l.Machines.Max != nil && *l.Machines.Max < 0 {
		return fmt.Errorf("reading %s: machines.max is %d, it must be 0 or more", source, *l.Machines.Max)
	}
	if l.Machines.Min != nil && *l.Machines.Min < 0 {
		return fmt.Errorf("reading %s: machines.min is %d, it must be 0 or more", source, *l.Machines.Min)
	}
	if l.Machines.RetireIdleAfter != nil && *l.Machines.RetireIdleAfter <= 0 {
		return fmt.Errorf("reading %s: machines.retire_idle_after is %s, it must be more than 0, such as \"60m\"", source, *l.Machines.RetireIdleAfter)
	}
	return nil
}

func environment(list func() []string) map[string]string {
	env := map[string]string{}
	if list == nil {
		return env
	}
	for _, kv := range list() {
		if k, v, ok := strings.Cut(kv, "="); ok {
			env[k] = v
		}
	}
	return env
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
