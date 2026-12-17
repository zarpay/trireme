package service

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
)

func Exec(exe, home string) string {
	data := miseDataDir(home)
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

func miseDataDir(home string) string {
	if d := os.Getenv("MISE_DATA_DIR"); d != "" {
		return d
	}
	if d := os.Getenv("XDG_DATA_HOME"); d != "" {
		return filepath.Join(d, "mise")
	}
	return filepath.Join(home, ".local", "share", "mise")
}

func SearchPath(lookPath func(string) (string, error), home string) (string, []string) {
	ascii := filepath.Join(home, ".ascii", "bin")
	info, err := os.Stat(filepath.Join(ascii, "boat"))
	hasASCIIBoat := err == nil && !info.IsDir()

	dirs := []string{}
	missing := []string{}
	for _, prog := range []string{"takt", "boat", "git", "ssh"} {
		p, err := lookPath(prog)
		switch {
		case err == nil:
			dirs = append(dirs, filepath.Dir(p))
		case prog != "boat" || !hasASCIIBoat:
			missing = append(missing, prog)
		}
	}
	if hasASCIIBoat {
		dirs = append(dirs, ascii)
	}
	dirs = append(dirs, "/usr/local/sbin", "/usr/local/bin", "/usr/sbin", "/usr/bin", "/sbin", "/bin")

	unique := []string{}
	for _, d := range dirs {
		if !slices.Contains(unique, d) {
			unique = append(unique, d)
		}
	}
	return strings.Join(unique, ":"), missing
}
