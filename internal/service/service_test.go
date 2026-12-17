package service_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zarpay/trireme/internal/service"
)

type recorder struct {
	calls    [][]string
	fail     string
	fragment string
}

func (r *recorder) run(_ context.Context, args ...string) ([]byte, error) {
	r.calls = append(r.calls, args)
	call := strings.Join(args, " ")
	if call == r.fail {
		return nil, errors.New("systemctl failed")
	}
	if strings.HasPrefix(call, "show ") {
		return []byte(r.fragment + "\n"), nil
	}
	return nil, nil
}

func (r *recorder) joined() []string {
	out := []string{}
	for _, c := range r.calls {
		out = append(out, strings.Join(c, " "))
	}
	return out
}

func TestUnit_File(t *testing.T) {
	tests := []struct {
		name string
		unit service.Unit
		want []string
	}{
		{
			"serve with the installer's PATH",
			service.Unit{Name: "trireme", Exec: "/opt/trireme", Env: []string{"PATH=/usr/bin:/home/you/.local/bin"}},
			[]string{"ExecStart=/opt/trireme serve\n", "Environment=PATH=/usr/bin:/home/you/.local/bin\n", "journalctl --user -u trireme", "WorkingDirectory=~\n", "WantedBy=default.target"},
		},
		{
			"serve flags after the command",
			service.Unit{Name: "trireme", Exec: "/opt/trireme", Args: []string{"--dry-run", "--every", "10s"}},
			[]string{"ExecStart=/opt/trireme serve --dry-run --every 10s\n"},
		},
		{
			"quotes a path with a space and escapes what systemd expands",
			service.Unit{Name: "trireme", Exec: "/home/a b/trireme", Env: []string{"PATH=/x%y:$HOME"}},
			[]string{`ExecStart="/home/a b/trireme" serve`, "Environment=PATH=/x%%y:$$HOME\n"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.unit.File()
			for _, w := range tt.want {
				if !strings.Contains(got, w) {
					t.Errorf("unit lacks %q:\n%s", w, got)
				}
			}
		})
	}
}

func TestInstall_WritesEnablesAndStartsTheUnit(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "systemd", "user")
	r := &recorder{}
	u := service.Unit{Name: "trireme", Exec: "/opt/trireme"}

	path, err := service.Install(context.Background(), r.run, dir, u)
	if err != nil {
		t.Fatal(err)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != u.File() {
		t.Errorf("unit file = %q, want %q", data, u.File())
	}
	want := []string{"show --property=FragmentPath --value trireme.service", "daemon-reload", "enable trireme.service", "restart trireme.service"}
	if got := r.joined(); !slices.Equal(got, want) {
		t.Errorf("systemctl calls = %q, want %q", got, want)
	}
}

func TestInstall_RewritesItsOwnUnit(t *testing.T) {
	dir := t.TempDir()
	r := &recorder{}
	if _, err := service.Install(context.Background(), r.run, dir, service.Unit{Name: "trireme", Exec: "/old/trireme"}); err != nil {
		t.Fatal(err)
	}
	path, err := service.Install(context.Background(), r.run, dir, service.Unit{Name: "trireme", Exec: "/new/trireme"})
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "ExecStart=/new/trireme serve") {
		t.Errorf("unit was not rewritten:\n%s", data)
	}
}

func TestInstall_RefusesAUnitAnotherProgramWrote(t *testing.T) {
	dir := t.TempDir()
	theirs := "[Service]\nExecStart=/usr/bin/takt serve\n"
	path := filepath.Join(dir, "takt.service")
	if err := os.WriteFile(path, []byte(theirs), 0o644); err != nil {
		t.Fatal(err)
	}
	r := &recorder{}

	_, err := service.Install(context.Background(), r.run, dir, service.Unit{Name: "takt", Exec: "/opt/trireme"})
	if err == nil || !strings.Contains(err.Error(), "Trireme did not write it") {
		t.Fatalf("err = %v, want a refusal", err)
	}
	if err := service.Uninstall(context.Background(), r.run, dir, "takt"); err == nil {
		t.Fatal("uninstall removed a unit Trireme did not write")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != theirs || len(r.calls) != 0 {
		t.Errorf("unit = %q, systemctl calls = %q; want both untouched", data, r.joined())
	}
}

func TestInstall_RefusesAUnitSystemdHasElsewhere(t *testing.T) {
	dir := t.TempDir()
	r := &recorder{fragment: "/run/user/1000/systemd/transient/takt-pool.service"}

	_, err := service.Install(context.Background(), r.run, dir, service.Unit{Name: "takt-pool", Exec: "/opt/trireme"})
	if err == nil || !strings.Contains(err.Error(), "systemd runs takt-pool.service from") {
		t.Fatalf("err = %v, want a refusal", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "takt-pool.service")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("unit file written: %v", err)
	}
	if len(r.calls) != 1 {
		t.Errorf("systemctl calls = %q, want only the lookup", r.joined())
	}
}

func TestInstall_RefusesANameThatIsNotAUnitName(t *testing.T) {
	for _, name := range []string{"", "../trireme", "a b"} {
		if _, err := service.Install(context.Background(), (&recorder{}).run, t.TempDir(), service.Unit{Name: name, Exec: "/opt/trireme"}); err == nil {
			t.Errorf("name %q: no error", name)
		}
	}
}

func TestInstall_FailsWhenSystemctlFails(t *testing.T) {
	r := &recorder{fail: "restart trireme.service"}
	if _, err := service.Install(context.Background(), r.run, t.TempDir(), service.Unit{Name: "trireme", Exec: "/opt/trireme"}); err == nil {
		t.Fatal("no error")
	}
}

func TestUninstall_StopsDisablesAndRemovesTheUnit(t *testing.T) {
	dir := t.TempDir()
	r := &recorder{}
	path, err := service.Install(context.Background(), r.run, dir, service.Unit{Name: "trireme", Exec: "/opt/trireme"})
	if err != nil {
		t.Fatal(err)
	}
	r.calls = nil

	if err := service.Uninstall(context.Background(), r.run, dir, "trireme"); err != nil {
		t.Fatal(err)
	}

	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("unit file still exists: %v", err)
	}
	want := []string{"disable --now trireme.service", "daemon-reload"}
	if got := r.joined(); !slices.Equal(got, want) {
		t.Errorf("systemctl calls = %q, want %q", got, want)
	}
}

func TestUninstall_SaysWhenNothingIsInstalled(t *testing.T) {
	r := &recorder{}
	err := service.Uninstall(context.Background(), r.run, t.TempDir(), "trireme")
	if err == nil || !strings.Contains(err.Error(), "not installed") {
		t.Fatalf("err = %v", err)
	}
	if len(r.calls) != 0 {
		t.Errorf("systemctl calls = %q, want none", r.joined())
	}
}

func TestDir_NeedsAnAbsoluteFolder(t *testing.T) {
	noHome := func() (string, error) { return "", errors.New("$HOME is not defined") }
	home := func() (string, error) { return "/home/you", nil }
	tests := []struct {
		name    string
		xdg     string
		home    func() (string, error)
		want    string
		wantErr bool
	}{
		{name: "XDG_CONFIG_HOME", xdg: "/cfg", home: noHome, want: "/cfg/systemd/user"},
		{name: "the home folder", home: home, want: "/home/you/.config/systemd/user"},
		{name: "a relative XDG_CONFIG_HOME", xdg: "cfg", home: home, want: "/home/you/.config/systemd/user"},
		{name: "no home folder", home: noHome, wantErr: true},
		{name: "a relative home folder", home: func() (string, error) { return "you", nil }, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			getenv := func(k string) string {
				if k == "XDG_CONFIG_HOME" {
					return tt.xdg
				}
				return ""
			}
			got, err := service.Dir(getenv, tt.home)
			if tt.wantErr {
				if err == nil {
					t.Errorf("Dir = %q, want an error", got)
				}
				return
			}
			if err != nil || got != tt.want {
				t.Errorf("Dir = %q, %v; want %q", got, err, tt.want)
			}
		})
	}
}
