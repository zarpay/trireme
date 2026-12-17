package boat

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/zarpay/trireme/internal/config"
	"github.com/zarpay/trireme/internal/provider"
)

const (
	apiURL   = "https://boat.dev/api/v1"
	sizesURL = "https://docs.boat.dev/machines.md"
	// Measured on Boat (2026-12-16): the kernel sees at most 95% of the nominal memory.
	visibleMemoryShare = 0.95
)

var (
	errSignedOut = errors.New("not signed in to Boat: run `boat login` or set BOAT_API_KEY")
	errNoCLI     = errors.New("the boat CLI is not installed: install it from https://docs.boat.dev")
)

type Options struct {
	Org         string
	Environment string
	Token       string
	Client      *http.Client
	CLI         string
	Owner       provider.Owner
	Log         io.Writer
}

type Provider struct {
	opts Options

	mu       sync.Mutex
	forwards map[string]*forward
}

func Open(account config.Account, client *http.Client, owner provider.Owner, log io.Writer) (*Provider, error) {
	var a struct {
		Org         string `toml:"org"`
		Environment string `toml:"environment"`
	}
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
		Client:      client,
		Owner:       owner,
		Log:         log,
	}), nil
}

func New(opts Options) *Provider {
	if opts.CLI == "" {
		opts.CLI = findCLI()
	}
	if opts.Log == nil {
		opts.Log = io.Discard
	}
	return &Provider{opts: opts, forwards: map[string]*forward{}}
}

func findCLI() string {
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

func Token(configHome string) (string, error) {
	if key := os.Getenv("BOAT_API_KEY"); key != "" {
		return key, nil
	}
	data, err := os.ReadFile(filepath.Join(configHome, "ascii", "boat", "config.json"))
	if errors.Is(err, os.ErrNotExist) {
		return "", errSignedOut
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
		return "", errSignedOut
	}
	return cfg.Token, nil
}

func (p *Provider) Name() string {
	return "boat"
}

func (p *Provider) MachineTypes(ctx context.Context) ([]provider.MachineType, error) {
	var limits struct {
		OveragePrices struct {
			VMHourDollars float64 `json:"vmHourDollars"`
		} `json:"overagePrices"`
		MachineTypes []struct {
			Type      string `json:"type"`
			Available bool   `json:"available"`
			Reason    string `json:"reason"`
		} `json:"machineTypes"`
	}
	if err := p.call(ctx, http.MethodGet, "/limits", nil, nil, &limits); err != nil {
		return nil, fmt.Errorf("limits: %w", err)
	}
	if limits.OveragePrices.VMHourDollars <= 0 {
		return nil, errors.New("limits: no hourly price for a default machine")
	}
	sizes, err := p.sizes(ctx)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", sizesURL, err)
	}
	base, ok := sizes["default"]
	if !ok {
		return nil, fmt.Errorf("%s: no size for default", sizesURL)
	}
	types := make([]provider.MachineType, 0, len(limits.MachineTypes))
	for _, mt := range limits.MachineTypes {
		s, ok := sizes[mt.Type]
		if !ok {
			return nil, fmt.Errorf("%s: no size for %s", sizesURL, mt.Type)
		}
		types = append(types, provider.MachineType{
			Name:      mt.Type,
			VCPU:      s.vcpu,
			MemoryMB:  int(float64(s.memoryGB*1024) * visibleMemoryShare),
			HourlyUSD: limits.OveragePrices.VMHourDollars * s.price / base.price,
			Traits:    []string{"linux", "amd64"},
			Available: mt.Available,
			Reason:    mt.Reason,
		})
	}
	return types, nil
}

type size struct {
	vcpu     int
	memoryGB int
	price    float64
}

func (p *Provider) sizes(ctx context.Context) (map[string]size, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, sizesURL, nil)
	if err != nil {
		return nil, err
	}
	page, err := p.send(req)
	if err != nil {
		return nil, err
	}
	return parseSizes(string(page))
}

func parseSizes(page string) (map[string]size, error) {
	sizes := map[string]size{}
	var cols map[string]int
	for line := range strings.Lines(page) {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "|") {
			if cols != nil {
				break
			}
			continue
		}
		cells := strings.Split(strings.Trim(line, "|"), "|")
		for i := range cells {
			cells[i] = strings.TrimSpace(cells[i])
		}
		if cols == nil {
			cols = sizeColumns(cells)
			continue
		}
		if len(cells) != len(cols) {
			continue
		}
		quoted := strings.Split(cells[cols["size"]], "`")
		if len(quoted) < 3 {
			continue
		}
		name := quoted[1]
		var s size
		var err error
		if s.price, err = strconv.ParseFloat(strings.Trim(cells[cols["per hour"]], `*\$ `), 64); err != nil {
			return nil, fmt.Errorf("price of %s: %w", name, err)
		}
		if _, err := fmt.Sscan(cells[cols["cpu"]], &s.vcpu); err != nil {
			return nil, fmt.Errorf("CPU of %s: %w", name, err)
		}
		if _, err := fmt.Sscan(cells[cols["ram"]], &s.memoryGB); err != nil {
			return nil, fmt.Errorf("RAM of %s: %w", name, err)
		}
		sizes[name] = s
	}
	if len(sizes) == 0 {
		return nil, errors.New("no table of sizes")
	}
	return sizes, nil
}

func sizeColumns(header []string) map[string]int {
	cols := map[string]int{}
	for i, c := range header {
		cols[strings.ToLower(c)] = i
	}
	for _, want := range []string{"size", "per hour", "cpu", "ram"} {
		if _, ok := cols[want]; !ok {
			return nil
		}
	}
	return cols
}

type statusError struct {
	code   int
	status string
	msg    string
}

func (e *statusError) Error() string {
	return e.status + ": " + e.msg
}

func isNotFound(err error) bool {
	var se *statusError
	return errors.As(err, &se) && se.code == http.StatusNotFound
}

func (p *Provider) call(ctx context.Context, method, path string, q url.Values, body, out any) error {
	if q == nil {
		q = url.Values{}
	}
	if p.opts.Org != "" && method != http.MethodPost {
		q.Set("org", p.opts.Org)
	}
	u := apiURL + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	var reader io.Reader
	if body != nil {
		data, err := json.Marshal(body)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, reader)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+p.opts.Token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if method == http.MethodDelete {
		req.Header.Set("X-Ascii-Confirm-Delete", strings.TrimPrefix(path, "/sandboxes/"))
	}
	data, err := p.send(req)
	if err != nil || out == nil {
		return err
	}
	if err := json.Unmarshal(data, out); err != nil {
		return fmt.Errorf("reading Boat's answer: %w", err)
	}
	return nil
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
	if resp.StatusCode >= 200 && resp.StatusCode <= 299 {
		return body, nil
	}
	var e struct {
		Message string `json:"message"`
	}
	msg := strings.TrimSpace(string(body[:min(len(body), 200)]))
	if json.Unmarshal(body, &e) == nil && e.Message != "" {
		msg = e.Message
	}
	return nil, &statusError{code: resp.StatusCode, status: resp.Status, msg: msg}
}

// command runs boat in its own process group, so that cancelling it also stops the ssh it starts.
func (p *Provider) command(ctx context.Context, verb string, args ...string) *exec.Cmd {
	full := []string{verb, "--no-update"}
	if p.opts.Org != "" {
		full = append(full, "--org", p.opts.Org)
	}
	cmd := exec.CommandContext(ctx, p.opts.CLI, append(full, args...)...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
	}
	cmd.WaitDelay = 5 * time.Second
	return cmd
}

func (p *Provider) logf(format string, args ...any) {
	fmt.Fprintf(p.opts.Log, "%s  "+format+"\n", append([]any{time.Now().Format(time.DateTime)}, args...)...)
}

func sleep(ctx context.Context, d time.Duration) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}

func tail(out []byte, n int) string {
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	return strings.Join(lines[max(0, len(lines)-n):], "\n")
}
