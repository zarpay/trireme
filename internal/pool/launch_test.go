package pool_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zarpay/trireme/internal/jobsystem"
	"github.com/zarpay/trireme/internal/pool"
	"github.com/zarpay/trireme/internal/provider"
	"github.com/zarpay/trireme/internal/state"
)

func TestEngine_Launch(t *testing.T) {
	tests := []struct {
		name          string
		files         map[string]string
		git           string
		env           []string
		source        string
		missing       bool
		wantImage     string
		wantProvision string
	}{
		{name: "user config", source: "plain"},
		{name: "no source folder", files: map[string]string{"config.toml": "[providers.boat]\nimage = \"user\"\n"}, wantImage: "user"},
		{name: "source folder that is gone", files: map[string]string{"config.toml": "[providers.boat]\nimage = \"user\"\n"}, source: "gone", missing: true, wantImage: "user"},
		{
			name:          "project templates",
			env:           []string{"MIRROR=core-mirror"},
			files:         map[string]string{"core/trireme.toml": "[providers.boat]\nimage = \"core\"\nprovision = \"seed {{env.MIRROR}} {{machine.name}} {{machine.provider}} {{machine.type}} from {{config_root}}\"\n"},
			source:        "core/mobile",
			wantImage:     "core",
			wantProvision: "seed core-mirror trireme-hans-r1 boat small from {dir}/core",
		},
		{
			name:          "main checkout",
			git:           "git init -q core && git -C core commit -q --allow-empty -m root",
			files:         map[string]string{"core/trireme.toml": "[providers.boat]\nprovision = \"seed {{git.main_root}}\"\n"},
			source:        "core/mobile",
			wantProvision: "seed {dir}/core",
		},
		{
			name:          "git worktree",
			git:           "git init -q core && git -C core commit -q --allow-empty -m root && git -C core worktree add -q ../wt",
			files:         map[string]string{"wt/trireme.toml": "[providers.boat]\nprovision = \"seed {{git.main_root}}\"\n"},
			source:        "wt/mobile",
			wantProvision: "seed {dir}/core",
		},
		{
			name:          "user file over the system file",
			files:         map[string]string{"system.toml": "[providers.boat]\nimage = \"system\"\nprovision = \"system\"\n", "config.toml": "[providers.boat]\nimage = \"user\"\n"},
			wantImage:     "user",
			wantProvision: "system",
		},
		{
			name:      "project over the user file",
			files:     map[string]string{"config.toml": "[providers.boat]\nimage = \"user\"\n", "p/trireme.toml": "[providers.boat]\nimage = \"project\"\n"},
			source:    "p/sub",
			wantImage: "project",
		},
		{
			name:          "inner project over an outer one",
			files:         map[string]string{"p/trireme.toml": "[providers.boat]\nimage = \"outer\"\nprovision = \"outer\"\n", "p/sub/trireme.toml": "[providers.boat]\nimage = \"inner\"\n"},
			source:        "p/sub",
			wantImage:     "inner",
			wantProvision: "outer",
		},
		{
			name:      "local file over the project file beside it",
			files:     map[string]string{"p/trireme.toml": "[providers.boat]\nimage = \"project\"\n", "p/trireme.local.toml": "[providers.boat]\nimage = \"local\"\n"},
			source:    "p",
			wantImage: "local",
		},
		{
			name:      "inner project file over an outer local file",
			files:     map[string]string{"p/trireme.local.toml": "[providers.boat]\nimage = \"outer-local\"\n", "p/sub/trireme.toml": "[providers.boat]\nimage = \"inner\"\n"},
			source:    "p/sub",
			wantImage: "inner",
		},
		{
			name:          "variables over every file",
			files:         map[string]string{"p/trireme.local.toml": "[providers.boat]\nimage = \"local\"\n"},
			env:           []string{"TRIREME_PROVIDERS_BOAT_IMAGE=env", "TRIREME_PROVIDERS_BOAT_PROVISION=echo {{machine.name}}"},
			source:        "p",
			wantImage:     "env",
			wantProvision: "echo trireme-hans-r1",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newWorld(t, "", false)
			w.env = tt.env
			if tt.git != "" {
				cmd := exec.Command("sh", "-c", tt.git)
				cmd.Dir = w.dir
				cmd.Env = append(os.Environ(), "GIT_AUTHOR_NAME=t", "GIT_AUTHOR_EMAIL=t@t", "GIT_COMMITTER_NAME=t", "GIT_COMMITTER_EMAIL=t@t")
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("%s: %v\n%s", tt.git, err, out)
				}
			}
			for name, content := range tt.files {
				w.write(name, content)
			}
			source := ""
			if tt.source != "" {
				source = w.path(tt.source)
			}
			if tt.source != "" && !tt.missing {
				w.write(tt.source+"/.keep", "")
			}
			w.waitFrom("job", source, 1, 2048)
			res := w.settle()

			if got := outcomes(res); !slices.Equal(got, []string{"launching boat small as " + first}) {
				t.Errorf("outcomes = %q", got)
			}
			want := []provider.Spec{{Type: "small", Name: first, Image: tt.wantImage, Labels: owned}}
			if got := w.provider.launched(); !reflect.DeepEqual(got, want) {
				t.Errorf("launches = %+v, want %+v", got, want)
			}
			scripts := []string{first + ": join " + first}
			kinds := []string{pool.KindLaunch, pool.KindEnlisted}
			if tt.wantProvision != "" {
				provision := strings.ReplaceAll(tt.wantProvision, "{dir}", w.dir)
				scripts = append([]string{first + ": " + provision}, scripts...)
				kinds = []string{pool.KindLaunch, pool.KindProvisioned, pool.KindEnlisted}
				l, ok, err := w.store.LastProvisionLog(context.Background(), first)
				if err != nil || !ok || l.Error != "" || string(l.Output) != "ran "+provision+"\n" {
					t.Errorf("provision log = %+v, %v, %v", l, ok, err)
				}
			}
			if !slices.Equal(w.provider.ran, scripts) {
				t.Errorf("scripts = %q, want %q", w.provider.ran, scripts)
			}
			if got := w.kinds(); !slices.Equal(got, kinds) {
				t.Errorf("events = %v, want %v", got, kinds)
			}
			if !slices.Equal(w.provider.connected, []string{first}) || !slices.Equal(w.jobs.enlisted, []string{first}) {
				t.Errorf("connected %v, enlisted %v", w.provider.connected, w.jobs.enlisted)
			}
			if ms := w.machines(); len(ms) != 1 || ms[0].State != state.MachineReady || ms[0].ProviderID != "bx_1" {
				t.Errorf("machines = %+v, want bx_1 ready", ms)
			}
		})
	}
}

func TestEngine_BringUp(t *testing.T) {
	tests := []struct {
		name    string
		config  string
		breakIt func(*world)
		want    string
		wantLog string
	}{
		{
			name:    "launch fails",
			breakIt: func(w *world) { w.provider.launchErr = errors.New("no capacity") },
			want:    "launch of trireme-hans-r1 failed: no capacity",
		},
		{
			name: "machine never gets ready",
			breakIt: func(w *world) {
				w.provider.launchErr = errors.New("still provisioning")
				w.provider.createThenFail = true
			},
			want: "launch of trireme-hans-r1 failed: still provisioning",
		},
		{
			name:   "provision fails",
			config: "provision = \"make setup || exit 1\"\n",
			breakIt: func(w *world) {
				w.provider.failScript = "exit 1"
			},
			want:    "provision of trireme-hans-r1 failed: exit status 1; read its output with: trireme logs trireme-hans-r1",
			wantLog: "provisioning failed\n",
		},
		{
			name:    "enlist fails after the worker joined",
			breakIt: func(w *world) { w.jobs.enlistErr, w.jobs.joinThenFail = errors.New("not ready"), true },
			want:    "enlist of trireme-hans-r1 failed: not ready",
		},
		{
			name:    "forward hangs",
			breakIt: func(w *world) { w.launchTimeout, w.provider.hang = 50*time.Millisecond, "connect" },
			want:    "connect of trireme-hans-r1 failed: did not finish within 50ms",
		},
		{
			name:    "provision hangs",
			config:  "provision = \"wait-for-network\"\n[machines]\nprovision_timeout = \"50ms\"\n",
			breakIt: func(w *world) { w.provider.hang = "wait-for-network" },
			want:    "provision of trireme-hans-r1 failed: did not finish within machines.provision_timeout = 50ms",
			wantLog: "still running\n",
		},
		{
			name:    "join hangs",
			breakIt: func(w *world) { w.joinTimeout, w.provider.hang = 50*time.Millisecond, "join" },
			want:    "enlist of trireme-hans-r1 failed: did not finish within 50ms",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newWorld(t, tt.config, false)
			tt.breakIt(w)
			w.restart()
			w.wait("job", 1, 2048)
			w.settle()

			if len(w.provider.machines) != 0 || w.jobs.worker(first) || len(w.machines()) != 0 {
				t.Errorf("left behind: at boat %v, in takt %v, on record %+v", w.provider.machines, w.jobs.worker(first), w.machines())
			}
			failed := slices.ContainsFunc(w.events(), func(ev state.Event) bool {
				return ev.Kind == pool.KindFailed && strings.HasPrefix(ev.Detail, tt.want)
			})
			if !failed {
				t.Errorf("events = %+v, want a failure %q", w.events(), tt.want)
			}
			if tt.wantLog != "" {
				l, _, err := w.store.LastProvisionLog(context.Background(), first)
				if err != nil || l.Error == "" || string(l.Output) != tt.wantLog {
					t.Errorf("provision log = %+v, %v; want the error and %q", l, err, tt.wantLog)
				}
			}
		})
	}
}

func TestEngine_BackoffUntil(t *testing.T) {
	t.Run("doubles with each failure", func(t *testing.T) {
		w := newWorld(t, "", false)
		w.provider.launchErr = errors.New("no capacity")
		w.wait("job", 1, 2048)
		w.settle()

		for _, step := range []struct {
			after time.Duration
			want  int
		}{
			{after: 30 * time.Second, want: 1},
			{after: 31 * time.Second, want: 2},
			{after: time.Minute + 50*time.Second, want: 2},
			{after: 11 * time.Second, want: 3},
		} {
			w.advance(step.after)
			w.settle()
			if got := len(w.provider.launched()); got != step.want {
				t.Fatalf("at %s: launches = %d, want %d", w.time().Format(time.TimeOnly), got, step.want)
			}
		}
		if !slices.Contains(w.kinds(), pool.KindBackoff) {
			t.Errorf("events = %v, want a backoff", w.kinds())
		}
	})

	t.Run("resets on success", func(t *testing.T) {
		w := newWorld(t, "", false)
		w.provider.launchErr = errors.New("no capacity")
		w.wait("job", 1, 2048)
		w.settle()
		w.provider.launchErr = nil
		w.advance(time.Minute)
		w.settle()
		w.jobs.work = nil
		w.advance(time.Minute)
		w.wait("next", 1, 2048)
		w.settle()

		if got := len(w.provider.launched()); got != 3 {
			t.Errorf("launches = %d, want the third at once after a success", got)
		}
	})

	t.Run("ignores a launch cut short by a stop", func(t *testing.T) {
		w := newWorld(t, "", false)
		w.provider.hold = make(chan struct{})
		w.wait("job", 1, 2048)
		ctx, cancel := context.WithCancel(context.Background())
		if _, err := w.engine.Pass(ctx); err != nil {
			t.Fatal(err)
		}
		cancel()
		w.engine.Wait()
		if len(w.machines()) != 0 || !slices.Contains(w.kinds(), pool.KindInterrupted) || slices.Contains(w.kinds(), pool.KindFailed) {
			t.Fatalf("machines %+v, events %v; want it cleaned up as interrupted, not failed", w.machines(), w.kinds())
		}

		w.provider.hold = nil
		w.advance(5 * time.Second)
		w.settle()
		if got := len(w.provider.launched()); got != 2 {
			t.Errorf("launches = %d, want the next at once", got)
		}
	})

	t.Run("holds only the failed config", func(t *testing.T) {
		w := newWorld(t, "", false)
		w.provider.failScript = "exit 1"
		w.write("bad/trireme.toml", "[providers.boat]\nprovision = \"make setup || exit 1\"\n")
		w.write("good/trireme.toml", "[providers.boat]\nprovision = \"make setup\"\n")
		w.waitFrom("bad", w.path("bad"), 1, 2048)
		w.settle()
		w.waitFrom("good", w.path("good"), 1, 2048)
		w.advance(40 * time.Second)
		res := w.settle()

		if got := outcomes(res); !strings.HasPrefix(got[0], "waits: boat small failed, next try at") || got[1] != "launching boat small as trireme-hans-r2" {
			t.Errorf("outcomes = %q, want bad backed off and good launched", got)
		}
	})
}

func TestEngine_Name(t *testing.T) {
	tests := []struct {
		name   string
		config string
		setup  func(*world)
		want   string
	}{
		{
			name:  "takt has a worker of that name",
			setup: func(w *world) { w.jobs.workers = []jobsystem.Worker{{Name: first}} },
			want:  "trireme-hans-r2",
		},
		{
			name:  "boat has a machine of that name",
			setup: func(w *world) { w.provider.add(provider.Machine{ID: "bx_other", Name: first}) },
			want:  "trireme-hans-r2",
		},
		{
			name:   "its own retired record has that name",
			config: "[machines]\nname = \"trireme-hans\"\n",
			setup: func(w *world) {
				err := w.store.AddMachine(context.Background(), state.Machine{Name: "trireme-hans", Provider: "boat", Type: "small", State: state.MachineRetired})
				if err != nil {
					w.t.Fatal(err)
				}
				w.jobs.workers = []jobsystem.Worker{{Name: "trireme-hans"}}
			},
			want: "trireme-hans",
		},
		{
			name:   "values",
			config: "[machines]\nname = \"{{provider}}-{{type}}-{{host}}-{{seq}}\"\n",
			want:   "boat-small-box-1",
		},
		{
			name:   "every try taken",
			config: "[machines]\nname = \"rocinante\"\n",
			setup:  func(w *world) { w.jobs.workers = []jobsystem.Worker{{Name: "rocinante"}} },
		},
		{
			name:   "against takt's rules",
			config: "[machines]\nname = \"Trireme_{{seq}}\"\n",
		},
		{
			name:   "reserved by takt",
			config: "[machines]\nname = \"local\"\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newWorld(t, tt.config, false)
			if tt.setup != nil {
				tt.setup(w)
			}
			w.wait("job", 1, 2048)
			res := w.settle()

			launched := w.provider.launched()
			if tt.want != "" {
				if len(launched) != 1 || launched[0].Name != tt.want {
					t.Errorf("launches = %+v, want %s", launched, tt.want)
				}
				return
			}
			if len(launched) != 0 || !slices.Equal(outcomes(res), []string{"waits: no free machine name"}) {
				t.Errorf("launches = %+v, outcomes %q; want the name refused", launched, outcomes(res))
			}
		})
	}
}
