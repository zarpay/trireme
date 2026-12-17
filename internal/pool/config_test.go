package pool_test

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zarpay/trireme/internal/jobsystem"
	"github.com/zarpay/trireme/internal/pool"
	"github.com/zarpay/trireme/internal/state"
)

// write puts a file under the world's folder and returns its path.
func (w *world) write(name, content string) string {
	w.t.Helper()
	path := w.path(name)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		w.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		w.t.Fatal(err)
	}
	return path
}

// folder makes a folder under the world's folder and returns its path.
func (w *world) folder(name string) string {
	w.t.Helper()
	path := w.path(name)
	if err := os.MkdirAll(path, 0o755); err != nil {
		w.t.Fatal(err)
	}
	return path
}

// waitFrom adds work submitted from folder.
func (w *world) waitFrom(id, folder string) {
	w.wait(id, 1, 2048)
	w.jobs.work[len(w.jobs.work)-1].Source = folder
}

func (w *world) provisionLog(machine string) state.ProvisionLog {
	w.t.Helper()
	l, ok, err := w.store.LastProvisionLog(context.Background(), machine)
	if err != nil || !ok {
		w.t.Fatalf("provisioning log of %s: %v, found %v", machine, err, ok)
	}
	return l
}

func TestConfig_ProjectImageAndProvisionRunBeforeEnlist(t *testing.T) {
	w := newLiveWorld(t, "")
	w.env = []string{"MIRROR=core-mirror"}
	project := w.write("core/trireme.toml", `[providers.boat]
image = "devbox-core-takt"
provision = "seed {{env.MIRROR}} {{machine.name}} {{machine.provider}} {{machine.type}} from {{config_root}}; docker ps --format '{{.Names}}'"
`)
	root := filepath.Dir(project)
	w.waitFrom("job", w.folder("core/mobile"))
	w.settle()

	launched := w.provider.launched()
	if len(launched) != 1 || launched[0].Image != "devbox-core-takt" {
		t.Fatalf("launches = %+v, want one from devbox-core-takt", launched)
	}
	provision := "trireme-hans-r1: seed core-mirror trireme-hans-r1 boat small from " + root + "; docker ps --format '{{.Names}}'"
	if got, want := w.provider.scripts(), []string{provision, "trireme-hans-r1: join trireme-hans-r1"}; !slices.Equal(got, want) {
		t.Errorf("scripts = %q, want %q", got, want)
	}
	if got, want := w.kinds(), []string{pool.KindLaunch, pool.KindProvisioned, pool.KindEnlisted}; !slices.Equal(got, want) {
		t.Errorf("events = %v, want %v", got, want)
	}
	if l := w.provisionLog("trireme-hans-r1"); l.Error != "" || !strings.HasPrefix(string(l.Output), "ran seed core-mirror") {
		t.Errorf("log = %+v", l)
	}
	if ms := w.machines(); len(ms) != 1 || ms[0].State != state.MachineReady {
		t.Errorf("machines = %+v", ms)
	}
}

func TestConfig_WorkWithoutAProjectUsesTheUserConfig(t *testing.T) {
	tests := []struct {
		name   string
		source func(w *world) string
	}{
		{"a folder without a trireme.toml", func(w *world) string { return w.folder("plain") }},
		{"no folder", func(*world) string { return "" }},
		{"a folder that is gone", func(w *world) string { return w.path("gone") }},
		{"a folder on another host", func(*world) string { return "relative/path" }},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newLiveWorld(t, "image = \"user-image\"\n")
			w.waitFrom("job", tt.source(w))
			w.settle()

			if launched := w.provider.launched(); len(launched) != 1 || launched[0].Image != "user-image" {
				t.Fatalf("launches = %+v, want one from user-image", launched)
			}
			if got := w.provider.scripts(); !slices.Equal(got, []string{"trireme-hans-r1: join trireme-hans-r1"}) {
				t.Errorf("scripts = %q, want only the join", got)
			}
		})
	}
}

func TestConfig_DeeperLayersWin(t *testing.T) {
	tests := []struct {
		name          string
		files         map[string]string
		env           []string
		wantImage     string
		wantProvision string
	}{
		{
			name:      "the user file over the system file",
			files:     map[string]string{"system.toml": "[providers.boat]\nimage = \"system\"\nprovision = \"from-system\"\n", "config.toml": "[providers.boat]\nimage = \"user\"\n"},
			wantImage: "user", wantProvision: "from-system",
		},
		{
			name:      "a project over the user file",
			files:     map[string]string{"config.toml": "[providers.boat]\nimage = \"user\"\n", "p/trireme.toml": "[providers.boat]\nimage = \"project\"\n"},
			wantImage: "project",
		},
		{
			name:      "an inner project over an outer one",
			files:     map[string]string{"p/trireme.toml": "[providers.boat]\nimage = \"outer\"\nprovision = \"outer\"\n", "p/sub/trireme.toml": "[providers.boat]\nimage = \"inner\"\n"},
			wantImage: "inner", wantProvision: "outer",
		},
		{
			name:      "trireme.local.toml over the trireme.toml beside it",
			files:     map[string]string{"p/sub/trireme.toml": "[providers.boat]\nimage = \"project\"\n", "p/sub/trireme.local.toml": "[providers.boat]\nimage = \"local\"\n"},
			wantImage: "local",
		},
		{
			name:      "an inner trireme.toml over an outer trireme.local.toml",
			files:     map[string]string{"p/trireme.local.toml": "[providers.boat]\nimage = \"outer-local\"\n", "p/sub/trireme.toml": "[providers.boat]\nimage = \"inner\"\n"},
			wantImage: "inner",
		},
		{
			name:      "a variable over every file",
			files:     map[string]string{"p/sub/trireme.toml": "[providers.boat]\nimage = \"project\"\n", "p/sub/trireme.local.toml": "[providers.boat]\nimage = \"local\"\n"},
			env:       []string{"TRIREME_PROVIDERS_BOAT_IMAGE=from-env", "TRIREME_PROVIDERS_BOAT_PROVISION=echo {{machine.name}}"},
			wantImage: "from-env", wantProvision: "echo trireme-hans-r1",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newLiveWorld(t, "")
			for name, content := range tt.files {
				w.write(name, content)
			}
			w.env = tt.env
			w.waitFrom("job", w.folder("p/sub"))
			w.settle()

			if launched := w.provider.launched(); len(launched) != 1 || launched[0].Image != tt.wantImage {
				t.Fatalf("launches = %+v, want one from %q", launched, tt.wantImage)
			}
			want := []string{"trireme-hans-r1: join trireme-hans-r1"}
			if tt.wantProvision != "" {
				want = append([]string{"trireme-hans-r1: " + tt.wantProvision}, want...)
			}
			if got := w.provider.scripts(); !slices.Equal(got, want) {
				t.Errorf("scripts = %q, want %q", got, want)
			}
		})
	}
}

func TestConfig_VariablesOverrideMachinesMax(t *testing.T) {
	tests := []struct {
		name string
		env  []string
		want string
	}{
		{"the user's limit", nil, "waits: the pool is full (machines.max = 0)"},
		{"TRIREME_MACHINES_MAX over it", []string{"TRIREME_MACHINES_MAX=1"}, "launch boat small"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newWorld(t, "[machines]\nmax = 0\n")
			w.env = tt.env
			w.waitFrom("job", w.folder("p"))
			res := w.pass()

			if got := res.Pass.Waiting[0].Outcome; got != "would "+tt.want && got != tt.want {
				t.Errorf("outcome = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestConfig_AProjectCannotLiftMachinesMax(t *testing.T) {
	w := newLiveWorld(t, "[machines]\nmax = 1\n")
	w.write("p/trireme.toml", "[machines]\nmax = 10\n")
	for _, id := range []string{"a", "b", "c"} {
		w.waitFrom(id, w.folder("p"))
	}
	w.settle()

	if got := len(w.provider.launched()); got > 1 {
		t.Errorf("launches = %d, want at most the user's machines.max = 1", got)
	}
}

func TestConfig_ABrokenProjectHoldsOnlyItsOwnWork(t *testing.T) {
	tests := []struct {
		name    string
		project string
		want    string
	}{
		{"an unknown template", "[providers.boat]\nprovision = \"echo {{machine.nmae}}\"\n", "providers.boat.provision uses {{machine.nmae}}, an unknown template"},
		{"an unset variable", "[providers.boat]\nimage = \"{{env.NOT_SET}}\"\n", "providers.boat.image uses {{env.NOT_SET}}, but NOT_SET is not set"},
		{"a machine template outside image and provision", "[machines]\nname = \"t-{{machine.name}}\"\n", "machines.name uses {{machine.name}}, an unknown template"},
		{"an account field", "[providers.boat]\norg = \"Other\"\n", "a project sets only image and provision of a provider: set providers.boat.org in the user config"},
		{"broken TOML", "[providers.boat\n", "toml"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newLiveWorld(t, "")
			file := w.write("broken/trireme.toml", tt.project)
			w.waitFrom("broken", w.folder("broken"))
			w.waitFrom("fine", w.folder("fine"))
			res := w.settle()

			outcome := res.Pass.Waiting[0].Outcome
			if !strings.Contains(outcome, file) || !strings.Contains(outcome, tt.want) {
				t.Errorf("outcome = %q, want it to name %s and say %q", outcome, file, tt.want)
			}
			if launched := w.provider.launched(); len(launched) != 1 {
				t.Errorf("launches = %+v, want one for the fine work only", launched)
			}
			assertDecisions(t, res.Recorded, decision{pool.KindConfigError, "broken", ""}, decision{pool.KindLaunch, "fine", "small"})
		})
	}
}

func TestConfig_ABrokenUserConfigStopsThePass(t *testing.T) {
	w := newWorld(t, "provision = \"{{nope}}\"\n")
	w.wait("job", 1, 2048)
	_, err := w.engine.Pass(context.Background())
	if err == nil || !strings.Contains(err.Error(), w.path("config.toml")) || !strings.Contains(err.Error(), "{{nope}}") {
		t.Fatalf("pass error = %v, want it to name the file and the template", err)
	}
}

func TestConfig_MachinesServeOnlyWorkOfTheirConfig(t *testing.T) {
	w := newLiveWorld(t, "")
	w.provider.hold = make(chan struct{})
	t.Cleanup(func() { close(w.provider.hold); w.engine.Wait() })
	w.write("a/trireme.toml", "[providers.boat]\nimage = \"image-a\"\n")
	w.write("b/trireme.toml", "[providers.boat]\nimage = \"image-b\"\n")
	w.waitFrom("a1", w.path("a"))
	w.pass()

	w.jobs.work = []jobsystem.Work{}
	w.waitFrom("b1", w.path("b"))
	w.advance(5 * time.Second)
	res := w.pass()
	if got := res.Pass.Waiting[0].Outcome; got != "launching boat small as trireme-hans-r2" {
		t.Errorf("outcome of b1 = %q, want a machine of its own config", got)
	}

	w.waitFrom("a2", w.path("a"))
	w.advance(5 * time.Second)
	res = w.pass()
	outcomes := []string{res.Pass.Waiting[0].Outcome, res.Pass.Waiting[1].Outcome}
	if want := []string{"waits for trireme-hans-r2 (launching)", "waits for trireme-hans-r1 (launching)"}; !slices.Equal(outcomes, want) {
		t.Errorf("outcomes = %q, want %q", outcomes, want)
	}
	images := []string{}
	for _, s := range w.provider.launched() {
		images = append(images, s.Image)
	}
	if !slices.Equal(images, []string{"image-a", "image-b"}) {
		t.Errorf("launched images = %v", images)
	}
}

func TestProvision_FailureDeletesTheMachineAndBacksOffItsConfig(t *testing.T) {
	w := newLiveWorld(t, "")
	w.provider.failScript = "exit 1"
	w.write("bad/trireme.toml", "[providers.boat]\nprovision = \"make setup || exit 1\"\n")
	w.write("good/trireme.toml", "[providers.boat]\nprovision = \"make setup\"\n")
	w.waitFrom("bad", w.folder("bad"))
	w.waitFrom("good", w.folder("good"))
	w.settle()

	if got := w.provider.deleted; !slices.Equal(got, []string{"bx_1"}) {
		t.Errorf("deleted = %v, want the machine whose script failed", got)
	}
	if !slices.Equal(w.jobs.enlisted, []string{"trireme-hans-r2"}) {
		t.Errorf("enlisted = %v, want only the machine whose script passed", w.jobs.enlisted)
	}
	if ms := w.machines(); len(ms) != 1 || ms[0].Name != "trireme-hans-r2" {
		t.Errorf("machines = %+v, want the failed one retired", ms)
	}
	l := w.provisionLog("trireme-hans-r1")
	if l.Error == "" || string(l.Output) != "provisioning failed\n" {
		t.Errorf("log = %+v, want the failure and its output", l)
	}
	failed := false
	for _, ev := range w.decisions() {
		if ev.Kind == pool.KindFailed && strings.Contains(ev.Detail, "provision of trireme-hans-r1 failed") && strings.Contains(ev.Detail, "trireme logs trireme-hans-r1") {
			failed = true
		}
	}
	if !failed {
		t.Errorf("no failure event points at the log: %+v", w.decisions())
	}

	w.advance(40 * time.Second)
	w.jobs.work = w.jobs.work[:1]
	w.waitFrom("good-2", w.path("good"))
	res := w.settle()
	if got := res.Pass.Waiting[0].Outcome; !strings.HasPrefix(got, "waits: boat small failed, next try at") {
		t.Errorf("outcome of bad = %q, want it backed off", got)
	}
	if got := res.Pass.Waiting[1].Outcome; got != "launching boat small as trireme-hans-r3" {
		t.Errorf("outcome of good-2 = %q, want another config not backed off", got)
	}
}

func TestLaunch_AStageThatHangsFailsAtItsDeadline(t *testing.T) {
	tests := []struct {
		name   string
		config string
		hang   string
		stage  string
	}{
		{"the provisioning script", "[machines]\nprovision_timeout = \"50ms\"\n[providers.boat]\nprovision = \"wait-for-network\"\n", "wait-for-network", "provision"},
		{"the join line", "[providers.boat]\n", "join", "enlist"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			w := newLiveWorld(t, "")
			w.write("config.toml", tt.config)
			w.joinTimeout = 50 * time.Millisecond
			w.restart()
			w.provider.hangScript = tt.hang
			w.wait("job", 1, 2048)
			w.settle()

			if !slices.Equal(w.provider.deleted, []string{"bx_1"}) {
				t.Errorf("deleted = %v, want the machine whose %s hung", w.provider.deleted, tt.stage)
			}
			found := false
			for _, ev := range w.decisions() {
				if ev.Kind == pool.KindFailed && strings.Contains(ev.Detail, tt.stage+" of trireme-hans-r1 failed") {
					found = true
				}
			}
			if !found {
				t.Errorf("no %s failure among %v", tt.stage, w.kinds())
			}
			if tt.stage == "provision" {
				if l := w.provisionLog("trireme-hans-r1"); !strings.Contains(l.Error, "provision_timeout = 50ms") || string(l.Output) != "still running\n" {
					t.Errorf("log = %+v, want the timeout and the output so far", l)
				}
			}
			w.advance(10 * time.Second)
			if got := w.pass().Pass.Waiting[0].Outcome; !strings.HasPrefix(got, "waits: boat small failed") {
				t.Errorf("outcome = %q, want a backoff", got)
			}
		})
	}
}

func TestConfig_PoolSettingsStayOutOfProjects(t *testing.T) {
	for _, setting := range []string{"max = 10", "min = 1", "retire_idle_after = \"1m\"", "provision_timeout = \"1h\""} {
		t.Run(setting, func(t *testing.T) {
			w := newLiveWorld(t, "")
			file := w.write("p/trireme.toml", "[machines]\n"+setting+"\n")
			w.waitFrom("job", w.folder("p"))
			res := w.settle()

			if got := res.Pass.Waiting[0].Outcome; !strings.Contains(got, file) || !strings.Contains(got, "for the whole pool") {
				t.Errorf("outcome = %q, want it to name %s", got, file)
			}
			if launched := w.provider.launched(); len(launched) != 0 {
				t.Errorf("launches = %+v, want none", launched)
			}
		})
	}
}
