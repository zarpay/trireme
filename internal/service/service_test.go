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

type systemctl struct {
	calls    []string
	fail     string
	fragment string
}

func (s *systemctl) run(_ context.Context, args ...string) ([]byte, error) {
	call := strings.Join(args, " ")
	s.calls = append(s.calls, call)
	switch {
	case call == s.fail:
		return nil, errors.New("systemctl failed")
	case strings.HasPrefix(call, "show "):
		return []byte(s.fragment + "\n"), nil
	}
	return nil, nil
}

const foreignUnit = "[Service]\nExecStart=/usr/bin/takt serve\n"

func TestUnit_File(t *testing.T) {
	tests := []struct {
		name string
		unit service.Unit
		want []string
	}{
		{
			name: "path",
			unit: service.Unit{Name: "trireme", Exec: "/opt/trireme", Env: []string{"PATH=/usr/bin:/home/you/.local/bin"}},
			want: []string{"ExecStart=/opt/trireme serve\n", "Environment=PATH=/usr/bin:/home/you/.local/bin\n", "journalctl --user -u trireme", "WorkingDirectory=~\n", "WantedBy=default.target"},
		},
		{
			name: "serve flags",
			unit: service.Unit{Name: "trireme", Exec: "/opt/trireme", Args: []string{"--dry-run", "--every", "10s"}},
			want: []string{"ExecStart=/opt/trireme serve --dry-run --every 10s\n"},
		},
		{
			name: "quoting",
			unit: service.Unit{Name: "trireme", Exec: "/home/a b/trireme", Env: []string{"PATH=/x%y:$HOME"}},
			want: []string{`ExecStart="/home/a b/trireme" serve`, "Environment=PATH=/x%%y:$$HOME\n"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.unit.File()
			for _, w := range tt.want {
				if !strings.Contains(got, w) {
					t.Errorf("File() lacks %q:\n%s", w, got)
				}
			}
		})
	}
}

func TestInstall(t *testing.T) {
	installCalls := []string{"show --property=FragmentPath --value trireme.service", "daemon-reload", "enable trireme.service", "restart trireme.service"}
	tests := []struct {
		name      string
		unitName  string
		existing  string
		systemctl systemctl
		wantErr   string
		refused   bool
		wantCalls []string
	}{
		{name: "new", unitName: "trireme", wantCalls: installCalls},
		{name: "own unit", unitName: "trireme", existing: service.Unit{Name: "trireme", Exec: "/old/trireme"}.File(), wantCalls: installCalls},
		{name: "foreign unit", unitName: "trireme", existing: foreignUnit, wantErr: "Trireme did not write it", refused: true},
		{
			name:      "unit elsewhere",
			unitName:  "trireme",
			systemctl: systemctl{fragment: "/run/user/1000/systemd/transient/trireme.service"},
			wantErr:   "systemd runs trireme.service from",
			refused:   true,
			wantCalls: installCalls[:1],
		},
		{name: "empty name", unitName: "", wantErr: "is not a unit name", refused: true},
		{name: "path as name", unitName: "../trireme", wantErr: "is not a unit name", refused: true},
		{name: "systemctl fails", unitName: "trireme", systemctl: systemctl{fail: "restart trireme.service"}, wantErr: "systemctl failed", wantCalls: installCalls},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, tt.unitName+".service")
			if tt.existing != "" {
				if err := os.WriteFile(path, []byte(tt.existing), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			unit := service.Unit{Name: tt.unitName, Exec: "/opt/trireme"}

			_, err := service.Install(context.Background(), tt.systemctl.run, dir, unit)

			if tt.wantErr == "" && err != nil {
				t.Fatalf("Install: %v", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("Install error = %v, want %q", err, tt.wantErr)
			}
			want := unit.File()
			if tt.refused {
				want = tt.existing
			}
			if got := readUnit(t, path); got != want {
				t.Errorf("unit file = %q, want %q", got, want)
			}
			if !slices.Equal(tt.systemctl.calls, tt.wantCalls) {
				t.Errorf("systemctl calls = %q, want %q", tt.systemctl.calls, tt.wantCalls)
			}
		})
	}
}

func TestUninstall(t *testing.T) {
	tests := []struct {
		name      string
		existing  string
		wantErr   string
		wantCalls []string
	}{
		{name: "installed", existing: service.Unit{Name: "trireme", Exec: "/opt/trireme"}.File(), wantCalls: []string{"disable --now trireme.service", "daemon-reload"}},
		{name: "not installed", wantErr: "not installed"},
		{name: "foreign unit", existing: foreignUnit, wantErr: "Trireme did not write it"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "trireme.service")
			if tt.existing != "" {
				if err := os.WriteFile(path, []byte(tt.existing), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			s := &systemctl{}

			err := service.Uninstall(context.Background(), s.run, dir, "trireme")

			if tt.wantErr == "" && err != nil {
				t.Fatalf("Uninstall: %v", err)
			}
			if tt.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tt.wantErr)) {
				t.Fatalf("Uninstall error = %v, want %q", err, tt.wantErr)
			}
			want := ""
			if tt.wantErr != "" {
				want = tt.existing
			}
			if got := readUnit(t, path); got != want {
				t.Errorf("unit file = %q, want %q", got, want)
			}
			if !slices.Equal(s.calls, tt.wantCalls) {
				t.Errorf("systemctl calls = %q, want %q", s.calls, tt.wantCalls)
			}
		})
	}
}

func readUnit(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return ""
	}
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}
