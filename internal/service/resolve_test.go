package service_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/zarpay/trireme/internal/service"
)

func touch(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o755); err != nil {
		t.Fatal(err)
	}
}

func TestExec(t *testing.T) {
	tests := []struct {
		name        string
		outside     bool
		shim        bool
		miseDataDir bool
		wantShim    bool
	}{
		{name: "outside mise", outside: true, shim: true},
		{name: "mise without shim"},
		{name: "mise shim", shim: true, wantShim: true},
		{name: "mise data dir", shim: true, miseDataDir: true, wantShim: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			data := filepath.Join(home, ".local", "share", "mise")
			t.Setenv("XDG_DATA_HOME", "")
			t.Setenv("MISE_DATA_DIR", "")
			if tt.miseDataDir {
				data = t.TempDir()
				t.Setenv("MISE_DATA_DIR", data)
			}
			exe := filepath.Join(data, "installs", "trireme", "0.1.0", "trireme")
			if tt.outside {
				exe = "/usr/local/bin/trireme"
			}
			shim := filepath.Join(data, "shims", "trireme")
			if tt.shim {
				touch(t, shim)
			}
			want := exe
			if tt.wantShim {
				want = shim
			}
			if got := service.Exec(exe, home); got != want {
				t.Errorf("Exec(%q) = %q, want %q", exe, got, want)
			}
		})
	}
}

func TestSearchPath(t *testing.T) {
	tests := []struct {
		name        string
		found       map[string]string
		asciiBoat   bool
		want        string
		wantMissing []string
	}{
		{
			name: "all found",
			found: map[string]string{
				"takt": "/home/you/.local/share/mise/installs/takt/latest/takt",
				"boat": "/home/you/.ascii/bin/boat",
				"git":  "/usr/bin/git",
				"ssh":  "/usr/bin/ssh",
			},
			want: "/home/you/.local/share/mise/installs/takt/latest:/home/you/.ascii/bin:/usr/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/sbin:/bin",
		},
		{
			name:        "boat in ascii bin",
			found:       map[string]string{"git": "/usr/bin/git", "ssh": "/usr/bin/ssh"},
			asciiBoat:   true,
			want:        "/usr/bin:$HOME/.ascii/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/sbin:/bin",
			wantMissing: []string{"takt"},
		},
		{
			name:        "boat missing",
			found:       map[string]string{"takt": "/usr/bin/takt", "git": "/usr/bin/git", "ssh": "/usr/bin/ssh"},
			want:        "/usr/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/sbin:/bin",
			wantMissing: []string{"boat"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			home := t.TempDir()
			if tt.asciiBoat {
				touch(t, filepath.Join(home, ".ascii", "bin", "boat"))
			}
			lookPath := func(prog string) (string, error) {
				if p, ok := tt.found[prog]; ok {
					return p, nil
				}
				return "", errors.New("not found")
			}

			got, missing := service.SearchPath(lookPath, home)

			if want := strings.ReplaceAll(tt.want, "$HOME", home); got != want {
				t.Errorf("SearchPath = %q, want %q", got, want)
			}
			if !slices.Equal(missing, tt.wantMissing) {
				t.Errorf("missing = %q, want %q", missing, tt.wantMissing)
			}
		})
	}
}
