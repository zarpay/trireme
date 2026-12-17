package cli_test

import (
	"bytes"
	"context"
	_ "embed"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zarpay/trireme/internal/catalog"
	"github.com/zarpay/trireme/internal/cli"
	"github.com/zarpay/trireme/internal/provider"
)

//go:embed testdata/machines.md
var machinesPage string

const (
	limitsJSON = `{
  "ok": true,
  "overagePrices": {"vmHourDollars": 0.036},
  "machineTypes": [
    {"type": "small", "available": true, "reason": null},
    {"type": "default", "available": true, "reason": null},
    {"type": "large", "available": true, "reason": null},
    {"type": "xlarge", "available": false, "reason": "needs the $100/month plan or higher"}
  ]
}`
	boatSignIn   = `{"api_url":"https://ascii.dev","token":"boat_user","org":null}`
	staleCatalog = `{"refreshed_at": "2026-12-15T12:00:00Z", "providers": {}}`
)

var (
	traits    = []string{"linux", "amd64"}
	noon      = time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	boatTypes = []provider.MachineType{
		{Name: "small", VCPU: 2, MemoryMB: 3891, HourlyUSD: 0.018, Traits: traits, Available: true},
		{Name: "default", VCPU: 4, MemoryMB: 7782, HourlyUSD: 0.036, Traits: traits, Available: true},
		{Name: "large", VCPU: 8, MemoryMB: 15564, HourlyUSD: 0.072, Traits: traits, Available: true},
		{Name: "xlarge", VCPU: 16, MemoryMB: 31129, HourlyUSD: 0.2, Traits: traits, Available: false, Reason: "needs the $100/month plan or higher"},
	}
)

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
		if auth := r.Header.Get("Authorization"); auth != "Bearer boat_user" && auth != "Bearer boat_env" {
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

type redirect struct{ target *url.URL }

func (r redirect) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.Host = req.URL.Host
	req.URL.Scheme = r.target.Scheme
	req.URL.Host = r.target.Host
	return http.DefaultTransport.RoundTrip(req)
}

type env struct {
	config string
	boat   *fakeBoat
	client *http.Client
}

func setup(t *testing.T, config string) *env {
	t.Helper()
	dir := t.TempDir()
	e := &env{config: filepath.Join(dir, "config"), boat: &fakeBoat{page: machinesPage}}
	t.Setenv("HOME", dir)
	t.Setenv("PATH", "")
	t.Setenv("XDG_CONFIG_HOME", e.config)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(dir, "cache"))
	t.Setenv("XDG_STATE_HOME", filepath.Join(dir, "state"))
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

func (e *env) signIn(t *testing.T) {
	t.Helper()
	writeFile(t, filepath.Join(e.config, "ascii", "boat", "config.json"), boatSignIn)
}

func (e *env) exec(ctx context.Context, out io.Writer, runTakt func(context.Context, ...string) ([]byte, error), args ...string) error {
	cmd := cli.New(e.client, func() time.Time { return noon }, runTakt)
	cmd.SetOut(out)
	cmd.SetErr(out)
	cmd.SetArgs(args)
	return cmd.ExecuteContext(ctx)
}

func (e *env) run(args ...string) (string, error) {
	var out bytes.Buffer
	err := e.exec(context.Background(), &out, fakeTakt, args...)
	return out.String(), err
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

func TestCatalogRefresh(t *testing.T) {
	tests := []struct {
		name      string
		config    string
		env       map[string]string
		signedOut bool
		cached    bool
		boat      func(*fakeBoat)
		wantOrg   string
		wantAuth  string
		wantErr   string
	}{
		{name: "org from config", config: "[providers.boat]\norg = \"ZAR\"\n", wantOrg: "ZAR", wantAuth: "Bearer boat_user"},
		{name: "org from variable", env: map[string]string{"TRIREME_PROVIDERS_BOAT_ORG": "ZAR"}, wantOrg: "ZAR", wantAuth: "Bearer boat_user"},
		{name: "api key", config: "[providers.boat]\n", env: map[string]string{"BOAT_API_KEY": "boat_env"}, signedOut: true, wantAuth: "Bearer boat_env"},
		{
			name:    "limits fail",
			config:  "[providers.boat]\n",
			cached:  true,
			boat:    func(f *fakeBoat) { f.limitsStatus = http.StatusForbidden },
			wantErr: "boat: limits: 403 Forbidden: No organization 'ZAR' that you belong to.",
		},
		{
			name:    "sizes page changed",
			config:  "[providers.boat]\n",
			cached:  true,
			boat:    func(f *fakeBoat) { f.page = "# Sizes\n\nNo table here.\n" },
			wantErr: "machines.md: no table of sizes",
		},
		{
			name:    "sizes page lacks a type",
			config:  "[providers.boat]\n",
			cached:  true,
			boat:    func(f *fakeBoat) { f.page = strings.Replace(machinesPage, "| `xlarge`", "| `huge`", 1) },
			wantErr: "no size for xlarge",
		},
		{name: "signed out", config: "[providers.boat]\n", signedOut: true, cached: true, wantErr: "boat login"},
		{name: "no config", wantErr: "add a [providers.<name>] section"},
		{name: "unknown provider", config: "[providers.boot]\n", wantErr: "Trireme knows no provider boot; it knows boat"},
		{name: "no providers", config: "# empty\n", wantErr: "no providers"},
		{name: "unknown setting", config: "[providers.boat]\norganisation = \"ZAR\"\n", wantErr: "unknown settings providers.boat.organisation"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e := setup(t, tt.config)
			for k, v := range tt.env {
				t.Setenv(k, v)
			}
			if !tt.signedOut {
				e.signIn(t)
			}
			catalogPath := filepath.Join(os.Getenv("XDG_CACHE_HOME"), "trireme", "catalog.json")
			if tt.cached {
				writeFile(t, catalogPath, staleCatalog)
			}
			if tt.boat != nil {
				tt.boat(e.boat)
			}

			out, err := e.run("catalog", "refresh")

			if tt.wantErr != "" {
				lastGood := "there is no catalogue yet"
				if tt.cached {
					lastGood = "kept the catalogue from 2026-12-15 12:00 UTC"
				}
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) || !strings.Contains(err.Error(), lastGood) {
					t.Fatalf("refresh error = %v, want %q and %q", err, tt.wantErr, lastGood)
				}
				if tt.cached {
					data, err := os.ReadFile(catalogPath)
					if err != nil || string(data) != staleCatalog {
						t.Errorf("catalogue = %s, %v; want it kept", data, err)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("refresh: %v", err)
			}
			c, err := catalog.Load(catalogPath)
			if err != nil {
				t.Fatal(err)
			}
			if !c.RefreshedAt.Equal(noon) || !reflect.DeepEqual(c.Providers["boat"], boatTypes) {
				t.Errorf("catalogue = %+v, want boat types %+v at %v", c, boatTypes, noon)
			}
			if !strings.Contains(out, "not available: needs the $100/month plan") {
				t.Errorf("output lacks the types:\n%s", out)
			}
			limits := e.boat.requests[0]
			if q := limits.URL.Query(); q.Has("org") != (tt.wantOrg != "") || q.Get("org") != tt.wantOrg {
				t.Errorf("limits org = %q, want %q", q.Get("org"), tt.wantOrg)
			}
			if got := limits.Header.Get("Authorization"); got != tt.wantAuth {
				t.Errorf("Authorization = %q, want %q", got, tt.wantAuth)
			}
			boatConfig, err := os.ReadFile(filepath.Join(e.config, "ascii", "boat", "config.json"))
			if tt.signedOut != os.IsNotExist(err) || !tt.signedOut && string(boatConfig) != boatSignIn {
				t.Errorf("Boat config = %q, %v; want it untouched", boatConfig, err)
			}
		})
	}
}
