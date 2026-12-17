package cli_test

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zarpay/trireme/internal/cli"
)

//go:embed testdata/machines.md
var machinesPage string

const limitsJSON = `{
  "ok": true,
  "overagePrices": {"vmHourDollars": 0.036},
  "machineTypes": [
    {"type": "small", "available": true, "reason": null},
    {"type": "default", "available": true, "reason": null},
    {"type": "large", "available": true, "reason": null},
    {"type": "xlarge", "available": false, "reason": "needs the $100/month plan or higher"}
  ]
}`

type machineType struct {
	Name      string  `json:"name"`
	VCPU      int     `json:"vcpu"`
	MemoryMB  int     `json:"memory_mb"`
	HourlyUSD float64 `json:"hourly_usd"`
	Available bool    `json:"available"`
	Reason    string  `json:"reason"`
}

type catalogFile struct {
	RefreshedAt time.Time                `json:"refreshed_at"`
	Providers   map[string][]machineType `json:"providers"`
}

type fakeBoat struct {
	limitsStatus int
	page         string
	mu           sync.Mutex
	requests     []*http.Request
}

func (f *fakeBoat) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.requests = append(f.requests, r)
	f.mu.Unlock()
	switch r.Host + r.URL.Path {
	case "boat.dev/api/v1/limits":
		if r.Header.Get("Authorization") != "Bearer boat_user" && r.Header.Get("Authorization") != "Bearer boat_env" {
			http.Error(w, `{"ok":false,"error":"unauthorized"}`, http.StatusUnauthorized)
			return
		}
		if f.limitsStatus != 0 {
			http.Error(w, `{"ok":false,"code":"not_org_member","message":"No organization 'ZAR' that you belong to."}`, f.limitsStatus)
			return
		}
		w.Write([]byte(limitsJSON))
	case "docs.boat.dev/machines.md":
		w.Write([]byte(f.page))
	default:
		http.NotFound(w, r)
	}
}

func (f *fakeBoat) saw(method, path string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.ContainsFunc(f.requests, func(r *http.Request) bool { return r.Method == method && r.URL.Path == path })
}

type env struct {
	config string
	cache  string
	boat   *fakeBoat
	client *http.Client
}

func setup(t *testing.T, config string) *env {
	t.Helper()
	dir := t.TempDir()
	e := &env{
		config: filepath.Join(dir, "config"),
		cache:  filepath.Join(dir, "cache"),
		boat:   &fakeBoat{page: machinesPage},
	}
	t.Setenv("XDG_CONFIG_HOME", e.config)
	t.Setenv("XDG_CACHE_HOME", e.cache)
	t.Setenv("BOAT_API_KEY", "")
	if config != "" {
		writeFile(t, filepath.Join(e.config, "trireme", "config.toml"), config)
	}

	server := httptest.NewServer(e.boat)
	t.Cleanup(server.Close)
	target, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	e.client = &http.Client{Transport: redirect{target: target}}
	return e
}

type redirect struct{ target *url.URL }

func (r redirect) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Host = req.URL.Host
	req.URL.Scheme = r.target.Scheme
	req.URL.Host = r.target.Host
	return http.DefaultTransport.RoundTrip(req)
}

func (e *env) signIn(t *testing.T) string {
	t.Helper()
	path := filepath.Join(e.config, "ascii", "boat", "config.json")
	writeFile(t, path, `{"api_url":"https://ascii.dev","token":"boat_user","org":null}`)
	return path
}

func (e *env) run(t *testing.T, at time.Time) (string, error) {
	t.Helper()
	cmd := cli.New(e.client, func() time.Time { return at }, nil)
	var out bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&out)
	cmd.SetArgs([]string{"catalog", "refresh"})
	err := cmd.ExecuteContext(context.Background())
	return out.String(), err
}

func (e *env) catalogPath() string {
	return filepath.Join(e.cache, "trireme", "catalog.json")
}

func (e *env) catalog(t *testing.T) catalogFile {
	t.Helper()
	data, err := os.ReadFile(e.catalogPath())
	if err != nil {
		t.Fatalf("reading catalogue: %v", err)
	}
	var c catalogFile
	if err := json.Unmarshal(data, &c); err != nil {
		t.Fatalf("decoding catalogue: %v", err)
	}
	return c
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

var noon = time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

func TestCatalogRefresh_WritesBoatMachineTypes(t *testing.T) {
	e := setup(t, "[providers.boat]\norg = \"ZAR\"\n")
	boatConfig := e.signIn(t)
	before, err := os.ReadFile(boatConfig)
	if err != nil {
		t.Fatal(err)
	}

	out, err := e.run(t, noon)
	if err != nil {
		t.Fatalf("refresh: %v", err)
	}

	want := []machineType{
		{Name: "small", VCPU: 2, MemoryMB: 3891, HourlyUSD: 0.018, Available: true},
		{Name: "default", VCPU: 4, MemoryMB: 7782, HourlyUSD: 0.036, Available: true},
		{Name: "large", VCPU: 8, MemoryMB: 15564, HourlyUSD: 0.072, Available: true},
		{Name: "xlarge", VCPU: 16, MemoryMB: 31129, HourlyUSD: 0.2, Available: false, Reason: "needs the $100/month plan or higher"},
	}
	c := e.catalog(t)
	if !c.RefreshedAt.Equal(noon) {
		t.Errorf("refreshed_at = %v, want %v", c.RefreshedAt, noon)
	}
	got := c.Providers["boat"]
	if len(got) != len(want) {
		t.Fatalf("boat types = %+v, want %+v", got, want)
	}
	for i := range want {
		g, w := got[i], want[i]
		if g.Name != w.Name || g.VCPU != w.VCPU || g.MemoryMB != w.MemoryMB || g.Available != w.Available || g.Reason != w.Reason || !near(g.HourlyUSD, w.HourlyUSD) {
			t.Errorf("type %d = %+v, want %+v", i, g, w)
		}
	}
	if !strings.Contains(out, "xlarge") || !strings.Contains(out, "not available: needs the $100/month plan") {
		t.Errorf("output does not list the types:\n%s", out)
	}

	limits := e.boat.requests[0]
	if limits.URL.Query().Get("org") != "ZAR" {
		t.Errorf("limits org = %q, want ZAR", limits.URL.Query().Get("org"))
	}

	after, err := os.ReadFile(boatConfig)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(before, after) {
		t.Errorf("Boat config changed:\n%s", after)
	}
	entries, err := os.ReadDir(filepath.Dir(boatConfig))
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 {
		t.Errorf("Boat config folder has %d entries, want only config.json", len(entries))
	}
}

func TestCatalogRefresh_TakesTheOrgFromAVariable(t *testing.T) {
	e := setup(t, "")
	e.signIn(t)
	t.Setenv("TRIREME_PROVIDERS_BOAT_ORG", "ZAR")

	if _, err := e.run(t, noon); err != nil {
		t.Fatalf("refresh: %v", err)
	}

	if got := e.boat.requests[0].URL.Query().Get("org"); got != "ZAR" {
		t.Errorf("limits org = %q, want ZAR", got)
	}
}

func TestCatalogRefresh_PrefersBoatAPIKey(t *testing.T) {
	e := setup(t, "[providers.boat]\n")
	t.Setenv("BOAT_API_KEY", "boat_env")

	if _, err := e.run(t, noon); err != nil {
		t.Fatalf("refresh: %v", err)
	}

	limits := e.boat.requests[0]
	if got := limits.Header.Get("Authorization"); got != "Bearer boat_env" {
		t.Errorf("Authorization = %q, want the API key", got)
	}
	if limits.URL.Query().Has("org") {
		t.Errorf("sent org %q without an org setting", limits.URL.Query().Get("org"))
	}
	if _, err := os.Stat(filepath.Join(e.config, "ascii")); !os.IsNotExist(err) {
		t.Errorf("created Boat's config folder: %v", err)
	}
}

func TestCatalogRefresh_FailureKeepsLastGoodCatalogue(t *testing.T) {
	tests := []struct {
		name      string
		breakBoat func(t *testing.T, e *env)
		wantErr   string
	}{
		{
			name:      "limits fail",
			breakBoat: func(_ *testing.T, e *env) { e.boat.limitsStatus = http.StatusForbidden },
			wantErr:   "boat: limits: 403 Forbidden: No organization 'ZAR' that you belong to.",
		},
		{
			name:      "sizes page changed",
			breakBoat: func(_ *testing.T, e *env) { e.boat.page = "# Sizes\n\nNo table here.\n" },
			wantErr:   "machines.md: no table of sizes",
		},
		{
			name:      "sizes page lacks a type",
			breakBoat: func(_ *testing.T, e *env) { e.boat.page = strings.Replace(machinesPage, "| `xlarge`", "| `huge`", 1) },
			wantErr:   "no size for xlarge",
		},
		{
			name: "signed out of Boat",
			breakBoat: func(t *testing.T, e *env) {
				if err := os.Remove(filepath.Join(e.config, "ascii", "boat", "config.json")); err != nil {
					t.Fatal(err)
				}
			},
			wantErr: "boat login",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := setup(t, "[providers.boat]\n")
			e.signIn(t)
			if _, err := e.run(t, noon); err != nil {
				t.Fatalf("first refresh: %v", err)
			}
			good, err := os.ReadFile(e.catalogPath())
			if err != nil {
				t.Fatal(err)
			}

			tt.breakBoat(t, e)
			_, err = e.run(t, noon.Add(24*time.Hour))

			if err == nil {
				t.Fatal("refresh succeeded, want an error")
			}
			if !strings.Contains(err.Error(), tt.wantErr) {
				t.Errorf("error = %q, want it to contain %q", err, tt.wantErr)
			}
			if !strings.Contains(err.Error(), "kept the catalogue from 2026-12-16 12:00 UTC") {
				t.Errorf("error = %q, want it to name the kept catalogue", err)
			}
			now, err := os.ReadFile(e.catalogPath())
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(good, now) {
				t.Errorf("catalogue changed after a failed refresh")
			}
		})
	}
}

func TestCatalogRefresh_FailsWithoutCatalogue(t *testing.T) {
	tests := []struct {
		name    string
		config  string
		wantErr string
	}{
		{name: "no config", wantErr: "add a [providers.<name>] section"},
		{name: "an unknown provider", config: "[providers.boot]\n", wantErr: "Trireme knows no provider boot; it knows boat"},
		{name: "no providers", config: "# empty\n", wantErr: "no providers"},
		{name: "unknown setting", config: "[providers.boat]\norganisation = \"ZAR\"\n", wantErr: "unknown settings providers.boat.organisation"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := setup(t, tt.config)
			e.signIn(t)

			_, err := e.run(t, noon)

			if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("error = %v, want it to contain %q", err, tt.wantErr)
			}
			if !strings.Contains(err.Error(), "there is no catalogue yet") {
				t.Errorf("error = %q, want it to say there is no catalogue", err)
			}
		})
	}
}

func near(a, b float64) bool {
	d := a - b
	return d < 1e-9 && d > -1e-9
}
