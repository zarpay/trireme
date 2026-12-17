package config

import (
	"bytes"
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
	Machines  Machines
	providers map[string]map[string]any
}

type Machines struct {
	Max              int
	Min              int
	Name             string
	RetireIdleAfter  time.Duration
	ProvisionTimeout time.Duration
}

type Machine struct {
	Provider  string
	Image     string
	Provision string
}

type MachineValues struct {
	Name, Provider, Type string
}

type Account struct {
	provider string
	values   map[string]any
}

type Layers struct {
	System string
	User   string
	Env    func() []string
}

type layer struct {
	Machines  machinesLayer             `toml:"machines"`
	Providers map[string]map[string]any `toml:"providers"`
}

type machinesLayer struct {
	Max              *int           `toml:"max"`
	Min              *int           `toml:"min"`
	Name             *string        `toml:"name"`
	RetireIdleAfter  *time.Duration `toml:"retire_idle_after"`
	ProvisionTimeout *time.Duration `toml:"provision_timeout"`
}

var (
	placeholder      = regexp.MustCompile(`\{\{\s*([a-z_]+(?:\.[A-Za-z_][A-Za-z0-9_]*)?)\s*\}\}`)
	nameTemplates    = []string{"user", "host", "seq", "provider", "type", "rand"}
	machineTemplates = []string{"machine.name", "machine.provider", "machine.type"}
)

func Default() Layers {
	return Layers{
		System: "/etc/trireme/config.toml",
		User:   filepath.Join(Home(), "trireme", "config.toml"),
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
		providers: map[string]map[string]any{},
	}
	env := map[string]string{}
	for _, kv := range l.Env() {
		k, v, _ := strings.Cut(kv, "=")
		env[k] = v
	}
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
	case len(c.providers) == 0:
		return Config{}, fmt.Errorf("no providers: add a [providers.<name>] section to %s", l.User)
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

func (c Config) Machine(provider string) (Machine, bool) {
	p, ok := c.providers[provider]
	if !ok {
		return Machine{}, false
	}
	image, _ := p["image"].(string)
	provision, _ := p["provision"].(string)
	return Machine{Provider: provider, Image: image, Provision: provision}, true
}

func (c Config) Accounts() map[string]Account {
	accounts := make(map[string]Account, len(c.providers))
	for name, p := range c.providers {
		values := maps.Clone(p)
		delete(values, "image")
		delete(values, "provision")
		accounts[name] = Account{provider: name, values: values}
	}
	return accounts
}

func (a Account) Decode(into any) error {
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(a.values); err != nil {
		return fmt.Errorf("providers.%s: %w", a.provider, err)
	}
	meta, err := toml.Decode(buf.String(), into)
	if err != nil {
		return fmt.Errorf("providers.%s: %w", a.provider, err)
	}
	return unknown(meta, "providers."+a.provider+".")
}

func (m Machine) Key() string {
	sum := sha256.Sum256([]byte(m.Provider + "\x00" + m.Image + "\x00" + m.Provision))
	return hex.EncodeToString(sum[:6])
}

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
	if err := unknown(meta, ""); err != nil {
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
	l := layer{Providers: map[string]map[string]any{}}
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
		default:
			rest, isProvider := strings.CutPrefix(name, "TRIREME_PROVIDERS_")
			provider, key, ok := strings.Cut(rest, "_")
			if !isProvider || !ok {
				continue
			}
			provider = strings.ToLower(provider)
			if l.Providers[provider] == nil {
				l.Providers[provider] = map[string]any{}
			}
			l.Providers[provider][strings.ToLower(key)] = v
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
	account := []string{}
	for _, name := range slices.Sorted(maps.Keys(l.Providers)) {
		for _, key := range slices.Sorted(maps.Keys(l.Providers[name])) {
			if key != "image" && key != "provision" {
				account = append(account, "providers."+name+"."+key)
			}
		}
	}
	if len(account) > 0 {
		return fmt.Errorf("a project sets only image and provision of a provider: set %s in the user config or TRIREME_* variables", strings.Join(account, ", "))
	}
	m := l.Machines
	if m.Max != nil || m.Min != nil || m.RetireIdleAfter != nil || m.ProvisionTimeout != nil {
		return errors.New("machines.max, min, retire_idle_after and provision_timeout are for the whole pool: set them in the user config or TRIREME_* variables, not in a project")
	}
	return nil
}

func (l layer) expand(root string, env map[string]string) error {
	if l.Machines.Name != nil {
		name, err := expand("machines.name", *l.Machines.Name, root, env, nameTemplates)
		if err != nil {
			return err
		}
		*l.Machines.Name = name
	}
	for _, name := range slices.Sorted(maps.Keys(l.Providers)) {
		p := l.Providers[name]
		for _, key := range slices.Sorted(maps.Keys(p)) {
			isMachine := key == "image" || key == "provision"
			s, ok := p[key].(string)
			if !ok && isMachine {
				return fmt.Errorf("providers.%s.%s is %v, it must be text", name, key, p[key])
			}
			if !ok {
				continue
			}
			keep := []string{}
			if isMachine {
				keep = machineTemplates
			}
			expanded, err := expand("providers."+name+"."+key, s, root, env, keep)
			if err != nil {
				return err
			}
			p[key] = expanded
		}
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
	for name, values := range l.Providers {
		if c.providers[name] == nil {
			c.providers[name] = map[string]any{}
		}
		maps.Copy(c.providers[name], values)
	}
}

func set[T any](dst, src *T) {
	if src != nil {
		*dst = *src
	}
}

func unknown(meta toml.MetaData, prefix string) error {
	undecoded := meta.Undecoded()
	if len(undecoded) == 0 {
		return nil
	}
	keys := make([]string, 0, len(undecoded))
	for _, k := range undecoded {
		keys = append(keys, prefix+k.String())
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

func Home() string {
	return xdgDir("XDG_CONFIG_HOME", ".config")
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
