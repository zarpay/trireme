package boat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/zarpay/trireme/internal/config"
	"github.com/zarpay/trireme/internal/provider"
)

const (
	apiURL   = "https://boat.dev/api/v1"
	sizesURL = "https://docs.boat.dev/machines.md"

	// Measured on Boat's small, default and large types (2026-12-16): the
	// kernel shows at most 95% of the nominal memory.
	visibleMemoryShare = 0.95
)

var ErrSignedOut = errors.New("not signed in to Boat: run `boat login` or set BOAT_API_KEY")

type Options struct {
	Org         string
	Environment string
	Token       string
	Client      *http.Client
	// CLI is the boat binary, for what Boat's API does not offer: SSH and
	// reverse forwards. Empty means FindCLI's answer.
	CLI string
	// User and Host are this Trireme's labels. Delete refuses machines
	// without them.
	User string
	Host string
	Log  io.Writer
}

type Provider struct {
	opts Options

	mu       sync.Mutex
	forwards map[string]*forward
}

// Account is Boat's part of [providers.boat].
type Account struct {
	Org         string `toml:"org"`
	Environment string `toml:"environment"`
}

// Open makes the Boat provider from its config and the user's Boat sign-in.
func Open(account config.Account, s provider.Setup) (provider.Provider, error) {
	var a Account
	if err := account.Decode(&a); err != nil {
		return nil, err
	}
	token, err := Token(config.Home())
	if err != nil {
		return nil, err
	}
	return New(Options{
		Org:         a.Org,
		Environment: a.Environment,
		Token:       token,
		Client:      s.Client,
		User:        s.User,
		Host:        s.Host,
		Log:         s.Log,
	}), nil
}

func New(opts Options) *Provider {
	if opts.CLI == "" {
		opts.CLI = FindCLI()
	}
	if opts.Log == nil {
		opts.Log = io.Discard
	}
	return &Provider{opts: opts, forwards: map[string]*forward{}}
}

// FindCLI looks for boat on PATH, then where Boat's installer puts it.
func FindCLI() string {
	if path, err := exec.LookPath("boat"); err == nil {
		return path
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	path := filepath.Join(home, ".ascii", "bin", "boat")
	if info, err := os.Stat(path); err == nil && info.Mode()&0o111 != 0 {
		return path
	}
	return ""
}

func (p *Provider) Name() string {
	return "boat"
}

func Token(configHome string) (string, error) {
	if key := os.Getenv("BOAT_API_KEY"); key != "" {
		return key, nil
	}
	data, err := os.ReadFile(filepath.Join(configHome, "ascii", "boat", "config.json"))
	if errors.Is(err, os.ErrNotExist) {
		return "", ErrSignedOut
	}
	if err != nil {
		return "", fmt.Errorf("reading Boat sign-in: %w", err)
	}
	var cfg struct {
		Token string `json:"token"`
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return "", fmt.Errorf("reading Boat sign-in: %w", err)
	}
	if cfg.Token == "" {
		return "", ErrSignedOut
	}
	return cfg.Token, nil
}

type limits struct {
	OveragePrices struct {
		VMHourDollars float64 `json:"vmHourDollars"`
	} `json:"overagePrices"`
	MachineTypes []struct {
		Type      string  `json:"type"`
		Available bool    `json:"available"`
		Reason    *string `json:"reason"`
	} `json:"machineTypes"`
}

type size struct {
	vcpu      int
	memoryGB  int
	listPrice float64
}

func (p *Provider) MachineTypes(ctx context.Context) ([]provider.MachineType, error) {
	l, err := p.limits(ctx)
	if err != nil {
		return nil, err
	}
	sizes, err := p.sizes(ctx)
	if err != nil {
		return nil, err
	}
	if l.OveragePrices.VMHourDollars <= 0 {
		return nil, errors.New("limits: no hourly price for a default machine")
	}
	base, ok := sizes["default"]
	if !ok {
		return nil, fmt.Errorf("%s: no size for default", sizesURL)
	}

	types := make([]provider.MachineType, 0, len(l.MachineTypes))
	for _, mt := range l.MachineTypes {
		s, ok := sizes[mt.Type]
		if !ok {
			return nil, fmt.Errorf("%s: no size for %s", sizesURL, mt.Type)
		}
		t := provider.MachineType{
			Name:      mt.Type,
			VCPU:      s.vcpu,
			MemoryMB:  int(float64(s.memoryGB*1024) * visibleMemoryShare),
			HourlyUSD: l.OveragePrices.VMHourDollars * s.listPrice / base.listPrice,
			Traits:    []string{"linux", "amd64"},
			Available: mt.Available,
		}
		if mt.Reason != nil {
			t.Reason = *mt.Reason
		}
		types = append(types, t)
	}
	if len(types) == 0 {
		return nil, errors.New("limits: no machine types")
	}
	return types, nil
}

func (p *Provider) limits(ctx context.Context) (limits, error) {
	var l limits
	if err := p.call(ctx, http.MethodGet, "/limits", nil, nil, nil, &l); err != nil {
		return limits{}, fmt.Errorf("limits: %w", err)
	}
	return l, nil
}

func (p *Provider) sizes(ctx context.Context) (map[string]size, error) {
	body, err := p.get(ctx, sizesURL)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", sizesURL, err)
	}
	sizes, err := parseSizes(string(body))
	if err != nil {
		return nil, fmt.Errorf("%s: %w", sizesURL, err)
	}
	return sizes, nil
}

func (p *Provider) get(ctx context.Context, u string) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	return p.send(req)
}

type statusError struct {
	code   int
	status string
	msg    string
}

func (e *statusError) Error() string {
	return e.status + ": " + e.msg
}

func (p *Provider) send(req *http.Request) ([]byte, error) {
	resp, err := p.opts.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, &statusError{code: resp.StatusCode, status: resp.Status, msg: errorMessage(body)}
	}
	return body, nil
}

func errorMessage(body []byte) string {
	var e struct {
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &e) == nil && e.Message != "" {
		return e.Message
	}
	return strings.TrimSpace(string(body[:min(len(body), 200)]))
}

func parseSizes(page string) (map[string]size, error) {
	var cols map[string]int
	width := 0
	sizes := map[string]size{}
	for line := range strings.Lines(page) {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "|") {
			if cols != nil {
				break
			}
			continue
		}
		cells := splitRow(line)
		if cols == nil {
			cols = header(cells)
			width = len(cells)
			continue
		}
		if len(cells) != width {
			continue
		}
		name := between(cells[cols["size"]], "`")
		if name == "" {
			continue
		}
		price, err := strconv.ParseFloat(strings.Trim(cells[cols["per hour"]], `*\$ `), 64)
		if err != nil {
			return nil, fmt.Errorf("price of %s: %w", name, err)
		}
		vcpu, err := leadingInt(cells[cols["cpu"]])
		if err != nil {
			return nil, fmt.Errorf("CPU of %s: %w", name, err)
		}
		mem, err := leadingInt(cells[cols["ram"]])
		if err != nil {
			return nil, fmt.Errorf("RAM of %s: %w", name, err)
		}
		sizes[name] = size{vcpu: vcpu, memoryGB: mem, listPrice: price}
	}
	if len(sizes) == 0 {
		return nil, errors.New("no table of sizes")
	}
	return sizes, nil
}

func header(cells []string) map[string]int {
	want := []string{"size", "per hour", "cpu", "ram"}
	cols := map[string]int{}
	for i, c := range cells {
		cols[strings.ToLower(c)] = i
	}
	for _, w := range want {
		if _, ok := cols[w]; !ok {
			return nil
		}
	}
	return cols
}

func splitRow(line string) []string {
	cells := strings.Split(strings.Trim(line, "|"), "|")
	for i, c := range cells {
		cells[i] = strings.TrimSpace(c)
	}
	return cells
}

func between(s, quote string) string {
	_, rest, ok := strings.Cut(s, quote)
	if !ok {
		return ""
	}
	inner, _, ok := strings.Cut(rest, quote)
	if !ok {
		return ""
	}
	return inner
}

func leadingInt(s string) (int, error) {
	digits, _, _ := strings.Cut(s, " ")
	return strconv.Atoi(digits)
}
