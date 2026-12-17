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

type Config struct {
	Machines Machines
	Boat     Boat
	hasBoat  bool
}

type Machines struct {
	Max              int
	Min              int
	Name             string
	RetireIdleAfter  time.Duration
	ProvisionTimeout time.Duration
}

type Boat struct {
	Org         string
	Environment string
	Image       string
	Provision   string
}

type Dirs struct {
	Config string
	Cache  string
	State  string
}

type Layers struct {
	System string
	User   string
	Env    func() []string
}

type layer struct {
	Machines  machinesLayer `toml:"machines"`
	Providers struct {
		Boat *boatLayer `toml:"boat"`
	} `toml:"providers"`
}

type machinesLayer struct {
	Max              *int           `toml:"max"`
	Min              *int           `toml:"min"`
	Name             *string        `toml:"name"`
	RetireIdleAfter  *time.Duration `toml:"retire_idle_after"`
	ProvisionTimeout *time.Duration `toml:"provision_timeout"`
}

type boatLayer struct {
	Org         *string `toml:"org"`
	Environment *string `toml:"environment"`
	Image       *string `toml:"image"`
	Provision   *string `toml:"provision"`
}

var (
	placeholder      = regexp.MustCompile(`\{\{\s*([a-z_]+(?:\.[A-Za-z_][A-Za-z0-9_]*)?)\s*\}\}`)
	nameTemplates    = []string{"user", "host", "seq", "provider", "type", "rand"}
	machineTemplates = []string{"machine.name", "machine.provider", "machine.type"}
)

func Default(configDir string) Layers {
	return Layers{
		System: "/etc/trireme/config.toml",
		User:   filepath.Join(configDir, "trireme", "config.toml"),
		Env:    os.Environ,
	}
}

func (l Layers) Resolve(workDir string) (Config, error) {
	c := Config{
		Machines: Machines{
			Max:              3,
			Name:             "trireme-{{user}}-{{rand}}",
			RetireIdleAfter:  time.Hour,
			ProvisionTimeout: 15 * time.Minute,
		},
	}
	env := environ(l.Env)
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
		return Config{}, fmt.Errorf("reading TRIREME_* variables: %w", err)
	}
	c.merge(envLayer)

	m := c.Machines
	switch {
	case !c.hasBoat:
		return Config{}, fmt.Errorf("no providers: add a [providers.boat] section to %s", l.User)
	case m.Max < 0:
		return Config{}, fmt.Errorf("machines.max is %d, it must be 0 or more", m.Max)
	case m.Min < 0:
		return Config{}, fmt.Errorf("machines.min is %d, it must be 0 or more", m.Min)
	case m.Min > m.Max:
		return Config{}, fmt.Errorf("machines.min is %d, it must be at most machines.max = %d", m.Min, m.Max)
	case m.RetireIdleAfter <= 0:
		return Config{}, fmt.Errorf("machines.retire_idle_after is %s, it must be more than 0, such as \"60m\"", m.RetireIdleAfter)
	case m.ProvisionTimeout <= 0:
		return Config{}, fmt.Errorf("machines.provision_timeout is %s, it must be more than 0, such as \"15m\"", m.ProvisionTimeout)
	}
	return c, nil
}

type accountLayer struct {
	Org         *string `toml:"org"`
	Environment *string `toml:"environment"`
}

func (l Layers) Account() (Boat, error) {
	env := environ(l.Env)
	var b Boat
	for _, path := range []string{l.System, l.User} {
		var f struct {
			Providers struct {
				Boat accountLayer `toml:"boat"`
			} `toml:"providers"`
		}
		_, err := toml.DecodeFile(path, &f)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err == nil {
			err = f.Providers.Boat.mergeInto(&b, filepath.Dir(path), env)
		}
		if err != nil {
			return Boat{}, fmt.Errorf("reading %s: %w", path, err)
		}
	}
	var vars accountLayer
	if v, ok := env["TRIREME_PROVIDERS_BOAT_ORG"]; ok {
		vars.Org = &v
	}
	if v, ok := env["TRIREME_PROVIDERS_BOAT_ENVIRONMENT"]; ok {
		vars.Environment = &v
	}
	if err := vars.mergeInto(&b, "", env); err != nil {
		return Boat{}, fmt.Errorf("reading TRIREME_* variables: %w", err)
	}
	return b, nil
}

func (a accountLayer) mergeInto(b *Boat, root string, env map[string]string) error {
	l := layer{}
	l.Providers.Boat = &boatLayer{Org: a.Org, Environment: a.Environment}
	if err := l.expand(root, env); err != nil {
		return err
	}
	set(&b.Org, a.Org)
	set(&b.Environment, a.Environment)
	return nil
}

func environ(list func() []string) map[string]string {
	env := map[string]string{}
	for _, kv := range list() {
		k, v, _ := strings.Cut(kv, "=")
		env[k] = v
	}
	return env
}

func (b Boat) Key() string {
	sum := sha256.Sum256([]byte(b.Image + "\x00" + b.Provision))
	return hex.EncodeToString(sum[:6])
}

func (b Boat) Render(name, typ string) Boat {
	values := map[string]string{"machine.name": name, "machine.provider": "boat", "machine.type": typ}
	fill := func(s string) string {
		return placeholder.ReplaceAllStringFunc(s, func(match string) string {
			if value, ok := values[placeholder.FindStringSubmatch(match)[1]]; ok {
				return value
			}
			return match
		})
	}
	b.Image = fill(b.Image)
	b.Provision = fill(b.Provision)
	return b
}

func (c *Config) mergeFile(path string, project bool, env map[string]string) error {
	l, err := readFile(path, project, env)
	if err != nil {
		return fmt.Errorf("reading %s: %w", path, err)
	}
	c.merge(l)
	return nil
}

func readFile(path string, project bool, env map[string]string) (layer, error) {
	var l layer
	meta, err := toml.DecodeFile(path, &l)
	if errors.Is(err, fs.ErrNotExist) {
		return layer{}, nil
	}
	if err != nil {
		return layer{}, err
	}
	if err := unknown(meta); err != nil {
		return layer{}, err
	}
	if project {
		if err := l.projectOnly(); err != nil {
			return layer{}, err
		}
	}
	if err := l.expand(filepath.Dir(path), env); err != nil {
		return layer{}, err
	}
	return l, nil
}

func fromEnv(env map[string]string) (layer, error) {
	l := layer{}
	boat := &boatLayer{}
	for _, name := range slices.Sorted(maps.Keys(env)) {
		v := env[name]
		var err error
		switch name {
		case "TRIREME_MACHINES_MAX":
			l.Machines.Max, err = envInt(name, v)
		case "TRIREME_MACHINES_MIN":
			l.Machines.Min, err = envInt(name, v)
		case "TRIREME_MACHINES_RETIRE_IDLE_AFTER":
			l.Machines.RetireIdleAfter, err = envDuration(name, v)
		case "TRIREME_MACHINES_PROVISION_TIMEOUT":
			l.Machines.ProvisionTimeout, err = envDuration(name, v)
		case "TRIREME_MACHINES_NAME":
			l.Machines.Name = &v
		case "TRIREME_PROVIDERS_BOAT_ORG":
			boat.Org, l.Providers.Boat = &v, boat
		case "TRIREME_PROVIDERS_BOAT_ENVIRONMENT":
			boat.Environment, l.Providers.Boat = &v, boat
		case "TRIREME_PROVIDERS_BOAT_IMAGE":
			boat.Image, l.Providers.Boat = &v, boat
		case "TRIREME_PROVIDERS_BOAT_PROVISION":
			boat.Provision, l.Providers.Boat = &v, boat
		}
		if err != nil {
			return layer{}, err
		}
	}
	return l, l.expand("", env)
}

func envInt(name, v string) (*int, error) {
	n, err := strconv.Atoi(v)
	if err != nil {
		return nil, fmt.Errorf("%s is %q, it must be a whole number", name, v)
	}
	return &n, nil
}

func envDuration(name, v string) (*time.Duration, error) {
	d, err := time.ParseDuration(v)
	if err != nil {
		return nil, fmt.Errorf("%s is %q, it must be a duration such as 20m", name, v)
	}
	return &d, nil
}

func (l layer) projectOnly() error {
	if b := l.Providers.Boat; b != nil && (b.Org != nil || b.Environment != nil) {
		return errors.New("a project sets only image and provision of a provider: set providers.boat.org and environment in the user config or TRIREME_* variables")
	}
	m := l.Machines
	if m.Max != nil || m.Min != nil || m.RetireIdleAfter != nil || m.ProvisionTimeout != nil {
		return errors.New("machines.max, min, retire_idle_after and provision_timeout are for the whole pool: set them in the user config or TRIREME_* variables, not in a project")
	}
	return nil
}

func (l layer) expand(root string, env map[string]string) error {
	type field struct {
		key   string
		value *string
		keep  []string
	}
	fields := []field{{"machines.name", l.Machines.Name, nameTemplates}}
	if b := l.Providers.Boat; b != nil {
		fields = append(fields,
			field{"providers.boat.org", b.Org, nil},
			field{"providers.boat.environment", b.Environment, nil},
			field{"providers.boat.image", b.Image, machineTemplates},
			field{"providers.boat.provision", b.Provision, machineTemplates},
		)
	}
	for _, f := range fields {
		if f.value == nil {
			continue
		}
		expanded, err := expand(f.key, *f.value, root, env, f.keep)
		if err != nil {
			return err
		}
		*f.value = expanded
	}
	return nil
}

func expand(key, value, root string, env map[string]string, keep []string) (string, error) {
	var problem error
	expanded := placeholder.ReplaceAllStringFunc(value, func(match string) string {
		name := placeholder.FindStringSubmatch(match)[1]
		envName, isEnv := strings.CutPrefix(name, "env.")
		switch {
		case slices.Contains(keep, name):
			return match
		case name == "config_root" && root != "":
			return root
		case name == "config_root":
			problem = fmt.Errorf("%s uses {{config_root}}, but a variable has no folder", key)
		case isEnv:
			if v, ok := env[envName]; ok {
				return v
			}
			problem = fmt.Errorf("%s uses %s, but %s is not set", key, match, envName)
		default:
			known := []string{"{{config_root}}", "{{env.NAME}}"}
			for _, k := range keep {
				known = append(known, "{{"+k+"}}")
			}
			problem = fmt.Errorf("%s uses %s, an unknown template; %s knows %s", key, match, key, strings.Join(known, ", "))
		}
		return match
	})
	return expanded, problem
}

func (c *Config) merge(l layer) {
	set(&c.Machines.Max, l.Machines.Max)
	set(&c.Machines.Min, l.Machines.Min)
	set(&c.Machines.Name, l.Machines.Name)
	set(&c.Machines.RetireIdleAfter, l.Machines.RetireIdleAfter)
	set(&c.Machines.ProvisionTimeout, l.Machines.ProvisionTimeout)
	if b := l.Providers.Boat; b != nil {
		c.hasBoat = true
		set(&c.Boat.Org, b.Org)
		set(&c.Boat.Environment, b.Environment)
		set(&c.Boat.Image, b.Image)
		set(&c.Boat.Provision, b.Provision)
	}
}

func set[T any](dst, src *T) {
	if src != nil {
		*dst = *src
	}
}

func unknown(meta toml.MetaData) error {
	undecoded := meta.Undecoded()
	if len(undecoded) == 0 {
		return nil
	}
	keys := make([]string, 0, len(undecoded))
	for _, k := range undecoded {
		keys = append(keys, k.String())
	}
	return fmt.Errorf("unknown settings %s", strings.Join(keys, ", "))
}

func projectFiles(workDir string) []string {
	files := []string{}
	if info, err := os.Stat(workDir); err != nil || !info.IsDir() {
		return files
	}
	for dir := filepath.Clean(workDir); ; dir = filepath.Dir(dir) {
		for _, name := range []string{"trireme.local.toml", "trireme.toml"} {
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

func XDG() (Dirs, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return Dirs{}, fmt.Errorf("finding the home folder: %w", err)
	}
	return Dirs{
		Config: xdg(home, "XDG_CONFIG_HOME", ".config"),
		Cache:  xdg(home, "XDG_CACHE_HOME", ".cache"),
		State:  xdg(home, "XDG_STATE_HOME", filepath.Join(".local", "state")),
	}, nil
}

func (d Dirs) CachePath(name string) string {
	return filepath.Join(d.Cache, "trireme", name)
}

func (d Dirs) StatePath(name string) string {
	return filepath.Join(d.State, "trireme", name)
}

func xdg(home, variable, fallback string) string {
	if dir := os.Getenv(variable); filepath.IsAbs(dir) {
		return dir
	}
	return filepath.Join(home, fallback)
}
