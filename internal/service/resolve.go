package service

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
)

var systemDirs = []string{"/usr/local/sbin", "/usr/local/bin", "/usr/sbin", "/usr/bin", "/sbin", "/bin"}

// Exec is what the unit runs for the binary at exe. mise installs each
// version in its own folder, so for a binary from mise the unit runs mise's
// shim, which runs the version mise has after an upgrade.
func Exec(exe string, getenv func(string) string, home string) string {
	data := miseDataDir(getenv, home)
	if real, err := filepath.EvalSymlinks(data); err == nil {
		data = real
	}
	if !strings.HasPrefix(exe, filepath.Join(data, "installs")+string(filepath.Separator)) {
		return exe
	}
	shim := filepath.Join(data, "shims", "trireme")
	if _, err := os.Lstat(shim); err != nil {
		return exe
	}
	return shim
}

func miseDataDir(getenv func(string) string, home string) string {
	if d := getenv("MISE_DATA_DIR"); d != "" {
		return d
	}
	if d := getenv("XDG_DATA_HOME"); d != "" {
		return filepath.Join(d, "mise")
	}
	return filepath.Join(home, ".local", "share", "mise")
}

// SearchPath is the PATH for the unit: the folders where lookPath finds the
// programs Trireme runs, Boat's own folder, and the system's folders. It
// also returns the programs lookPath did not find.
func SearchPath(lookPath func(string) (string, error), home string) (string, []string) {
	dirs := []string{}
	missing := []string{}
	add := func(dir string) {
		if !slices.Contains(dirs, dir) {
			dirs = append(dirs, dir)
		}
	}
	ascii := filepath.Join(home, ".ascii", "bin")
	for _, prog := range []string{"takt", "boat", "git", "ssh"} {
		p, err := lookPath(prog)
		if err != nil {
			if prog == "boat" && isFile(filepath.Join(ascii, prog)) {
				continue
			}
			missing = append(missing, prog)
			continue
		}
		if abs, err := filepath.Abs(p); err == nil {
			p = abs
		}
		add(filepath.Dir(p))
	}
	if isFile(filepath.Join(ascii, "boat")) {
		add(ascii)
	}
	for _, d := range systemDirs {
		add(d)
	}
	return strings.Join(dirs, ":"), missing
}

func isFile(path string) bool {
	info, err := os.Stat(path)
	return err == nil && !info.IsDir()
}
