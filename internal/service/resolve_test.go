package service_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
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
	home := t.TempDir()
	data := filepath.Join(home, ".local", "share", "mise")
	installed := filepath.Join(data, "installs", "github-zarpay-trireme", "0.1.0", "trireme")
	touch(t, installed)
	noEnv := func(string) string { return "" }

	t.Run("a binary outside mise runs as it is", func(t *testing.T) {
		if got := service.Exec("/usr/local/bin/trireme", noEnv, home); got != "/usr/local/bin/trireme" {
			t.Errorf("exec = %q", got)
		}
	})
	t.Run("a binary from mise without a shim runs as it is", func(t *testing.T) {
		if got := service.Exec(installed, noEnv, home); got != installed {
			t.Errorf("exec = %q", got)
		}
	})

	shim := filepath.Join(data, "shims", "trireme")
	touch(t, shim)

	t.Run("a binary from mise runs through mise's shim", func(t *testing.T) {
		if got := service.Exec(installed, noEnv, home); got != shim {
			t.Errorf("exec = %q, want %q", got, shim)
		}
	})
	t.Run("MISE_DATA_DIR moves mise's folder", func(t *testing.T) {
		other := t.TempDir()
		bin := filepath.Join(other, "installs", "trireme", "0.1.0", "trireme")
		touch(t, bin)
		touch(t, filepath.Join(other, "shims", "trireme"))
		env := func(k string) string {
			if k == "MISE_DATA_DIR" {
				return other
			}
			return ""
		}
		if got, want := service.Exec(bin, env, home), filepath.Join(other, "shims", "trireme"); got != want {
			t.Errorf("exec = %q, want %q", got, want)
		}
	})
}

func TestSearchPath(t *testing.T) {
	found := map[string]string{
		"takt": "/home/you/.local/share/mise/installs/takt/latest/takt",
		"boat": "/home/you/.ascii/bin/boat",
		"git":  "/usr/bin/git",
		"ssh":  "/usr/bin/ssh",
	}
	lookPath := func(prog string) (string, error) {
		if p, ok := found[prog]; ok {
			return p, nil
		}
		return "", errors.New("not found")
	}

	t.Run("keeps only the programs' folders and the system's", func(t *testing.T) {
		got, missing := service.SearchPath(lookPath, t.TempDir())
		want := "/home/you/.local/share/mise/installs/takt/latest:/home/you/.ascii/bin:/usr/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/sbin:/bin"
		if got != want || len(missing) != 0 {
			t.Errorf("path = %q, missing = %q; want %q and none", got, missing, want)
		}
	})

	t.Run("finds boat in ~/.ascii/bin when PATH lacks it", func(t *testing.T) {
		delete(found, "boat")
		delete(found, "takt")
		home := t.TempDir()
		touch(t, filepath.Join(home, ".ascii", "bin", "boat"))
		got, missing := service.SearchPath(lookPath, home)
		want := "/usr/bin:" + filepath.Join(home, ".ascii", "bin") + ":/usr/local/sbin:/usr/local/bin:/usr/sbin:/sbin:/bin"
		if got != want {
			t.Errorf("path = %q, want %q", got, want)
		}
		if !slices.Equal(missing, []string{"takt"}) {
			t.Errorf("missing = %q, want takt", missing)
		}
	})
}
