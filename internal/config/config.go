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

const (
	DefaultMaxMachines      = 3
	DefaultName             = "trireme-{{user}}-{{rand}}"
	DefaultRetireIdleAfter  = time.Hour
	DefaultProvisionTimeout = 15 * time.Minute

	SystemPath  = "/etc/trireme/config.toml"
	ProjectFile = "trireme.toml"
	LocalFile   = "trireme.local.toml"
)

type Config struct {
	Machines  Machines
	providers map[string]*providerConfig
}

type Machines struct {
	Max             int
	Min             int
	Name            string
	RetireIdleAfter time.Duration
	// ProvisionTimeout bounds the provisioning script, so that a script
	// that hangs does not hold a billed machine.
	ProvisionTimeout time.Duration
}

type providerConfig struct {
	machine Machine
	account Account
}

// Machine is what a provider needs to launch and prepare one machine for
// some work. Machines with the same Key serve the same work.
type Machine struct {
	Provider string
	// Image is the snapshot machines launch from. Empty means the
	// provider's base image.
	Image string
	// Provision is a script that runs on each machine before it enlists.
	Provision string
}

// Account is the rest of a [providers.<name>] table: the provider's own
// settings, such as the account it bills. The provider's package decodes it.
type Account struct {
	provider string
	values   map[string]any
}

// Decode fills into, a struct with toml tags, and refuses settings it
// lacks a field for.
func (a Account) Decode(into any) error {
	var buf bytes.Buffer
	if err := toml.NewEncoder(&buf).Encode(a.values); err != nil {
		return fmt.Errorf("providers.%s: %w", a.provider, err)
	}
	meta, err := toml.Decode(buf.String(), into)
	if err != nil {
		return fmt.Errorf("providers.%s: %w", a.provider, err)
	}
	if undecoded := meta.Undecoded(); len(undecoded) > 0 {
		keys := make([]string, 0, len(undecoded))
		for _, k := range undecoded {
			keys = append(keys, "providers."+a.provider+"."+k.String())
		}
		return fmt.Errorf("unknown settings %s", strings.Join(keys, ", "))
	}
	return nil
}

// Machine gives the machine config of a provider, if this config has it.
func (c Config) Machine(provider string) (Machine, bool) {
	p, ok := c.providers[provider]
	if !ok {
		return Machine{}, false
	}
	return p.machine, true
}

func (c Config) Accounts() map[string]Account {
	accounts := make(map[string]Account, len(c.providers))
	for name, p := range c.providers {
		accounts[name] = p.account
	}
	return accounts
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
	c := Config{
		Machines:  Machines{Max: DefaultMaxMachines, Name: DefaultName, RetireIdleAfter: DefaultRetireIdleAfter, ProvisionTimeout: DefaultProvisionTimeout},
		providers: map[string]*providerConfig{},
	}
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
	if len(c.providers) == 0 {
		return Config{}, fmt.Errorf("no providers: add a [providers.<name>] section to %s", l.User)
	}
	if c.Machines.Min > c.Machines.Max {
		return Config{}, fmt.Errorf("machines.min is %d, it must be at most machines.max = %d", c.Machines.Min, c.Machines.Max)
	}
	return c, nil
}

type layer struct {
	Providers map[string]*providerLayer
	Machines  machinesLayer
}

type machinesLayer struct {
	Max              *int           `toml:"max"`
	Min              *int           `toml:"min"`
	Name             *string        `toml:"name"`
	RetireIdleAfter  *time.Duration `toml:"retire_idle_after"`
	ProvisionTimeout *time.Duration `toml:"provision_timeout"`
}

type providerLayer struct {
	Image     *string
	Provision *string
	Account   map[string]any
}

func (l *layer) provider(name string) *providerLayer {
	p, ok := l.Providers[name]
	if !ok {
		p = &providerLayer{Account: map[string]any{}}
		l.Providers[name] = p
	}
	return p
}

// set puts one setting of [providers.<name>] where it belongs: image and
// provision are machine config, the rest is the provider's account.
func (p *providerLayer) set(name, key string, value any) error {
	if key != "image" && key != "provision" {
		p.Account[key] = value
		return nil
	}
	s, ok := value.(string)
	if !ok {
		return fmt.Errorf("providers.%s.%s is %v, it must be text", name, key, value)
	}
	if key == "image" {
		p.Image = &s
	} else {
		p.Provision = &s
	}
	return nil
}

func (c *Config) mergeFile(path string, project bool, env map[string]string) error {
	if path == "" {
		return nil
	}
	var file struct {
		Providers map[string]map[string]any `toml:"providers"`
		Machines  machinesLayer             `toml:"machines"`
	}
	meta, err := toml.DecodeFile(path, &file)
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
	l := layer{Providers: map[string]*providerLayer{}, Machines: file.Machines}
	for _, name := range slices.Sorted(maps.Keys(file.Providers)) {
		p := l.provider(name)
		for key, value := range file.Providers[name] {
			if err := p.set(name, key, value); err != nil {
				return fmt.Errorf("reading %s: %w", path, err)
			}
		}
	}
	if err := l.validate(path); err != nil {
		return err
	}
	if project {
		if err := l.projectOnly(path); err != nil {
			return err
		}
	}
	if err := l.expand(filepath.Dir(path), env); err != nil {
		return fmt.Errorf("reading %s: %w", path, err)
	}
	c.merge(l)
	return nil
}

// projectOnly refuses what a project must not set: a project changes the
// machines for its own work, not the accounts or the whole pool.
func (l layer) projectOnly(path string) error {
	for _, name := range slices.Sorted(maps.Keys(l.Providers)) {
		if account := l.Providers[name].Account; len(account) > 0 {
			keys := []string{}
			for _, k := range slices.Sorted(maps.Keys(account)) {
				keys = append(keys, "providers."+name+"."+k)
			}
			return fmt.Errorf("reading %s: a project sets only image and provision of a provider: set %s in the user config or TRIREME_* variables", path, strings.Join(keys, ", "))
		}
	}
	m := l.Machines
	if m.Max != nil || m.Min != nil || m.RetireIdleAfter != nil || m.ProvisionTimeout != nil {
		return fmt.Errorf("reading %s: machines.max, min, retire_idle_after and provision_timeout are for the whole pool: set them in the user config or TRIREME_* variables, not in a project", path)
	}
	return nil
}

func (c *Config) merge(l layer) {
	set(&c.Machines.Max, l.Machines.Max)
	set(&c.Machines.Min, l.Machines.Min)
	set(&c.Machines.Name, l.Machines.Name)
	set(&c.Machines.RetireIdleAfter, l.Machines.RetireIdleAfter)
	set(&c.Machines.ProvisionTimeout, l.Machines.ProvisionTimeout)
	for name, p := range l.Providers {
		dst, ok := c.providers[name]
		if !ok {
			dst = &providerConfig{
				machine: Machine{Provider: name},
				account: Account{provider: name, values: map[string]any{}},
			}
			c.providers[name] = dst
		}
		set(&dst.machine.Image, p.Image)
		set(&dst.machine.Provision, p.Provision)
		maps.Copy(dst.account.values, p.Account)
	}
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
	machine := []string{"machine.name", "machine.provider", "machine.type"}
	for _, name := range slices.Sorted(maps.Keys(l.Providers)) {
		p := l.Providers[name]
		prefix := "providers." + name + "."
		if err := expandValue(prefix+"image", p.Image, root, env, machine); err != nil {
			return err
		}
		if err := expandValue(prefix+"provision", p.Provision, root, env, machine); err != nil {
			return err
		}
		for _, key := range slices.Sorted(maps.Keys(p.Account)) {
			s, ok := p.Account[key].(string)
			if !ok {
				continue
			}
			if err := expandValue(prefix+key, &s, root, env, nil); err != nil {
				return err
			}
			p.Account[key] = s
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

// envKeys maps each TRIREME_MACHINES_* variable to the setting it overrides.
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
	"TRIREME_MACHINES_PROVISION_TIMEOUT": func(l *layer, v string) error {
		d, err := time.ParseDuration(v)
		if err != nil {
			return fmt.Errorf("TRIREME_MACHINES_PROVISION_TIMEOUT is %q, it must be a duration such as 15m", v)
		}
		l.Machines.ProvisionTimeout = &d
		return nil
	},
	"TRIREME_MACHINES_NAME": func(l *layer, v string) error { l.Machines.Name = &v; return nil },
}

// providerEnvPrefix starts TRIREME_PROVIDERS_<NAME>_<KEY>, which sets
// providers.<name>.<key>. The first _ after the prefix ends the name.
const providerEnvPrefix = "TRIREME_PROVIDERS_"

func fromEnv(env map[string]string) (layer, error) {
	l := layer{Providers: map[string]*providerLayer{}}
	for _, name := range slices.Sorted(maps.Keys(env)) {
		v := env[name]
		if apply, ok := envKeys[name]; ok {
			if err := apply(&l, v); err != nil {
				return layer{}, err
			}
			continue
		}
		provider, key, ok := strings.Cut(strings.TrimPrefix(name, providerEnvPrefix), "_")
		if !strings.HasPrefix(name, providerEnvPrefix) || !ok || provider == "" || key == "" {
			continue
		}
		provider, key = strings.ToLower(provider), strings.ToLower(key)
		if err := l.provider(provider).set(provider, key, v); err != nil {
			return layer{}, fmt.Errorf("reading %s: %w", name, err)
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
	if l.Machines.ProvisionTimeout != nil && *l.Machines.ProvisionTimeout <= 0 {
		return fmt.Errorf("reading %s: machines.provision_timeout is %s, it must be more than 0, such as \"15m\"", source, *l.Machines.ProvisionTimeout)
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
