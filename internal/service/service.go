// Package service runs Trireme as a systemd user service.
package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// marker is how Trireme knows a unit file is its own, so that it never
// overwrites or removes another program's unit.
const marker = "# Written by trireme service install."

var validName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.@-]*$`)

// Systemctl runs `systemctl --user` with args.
type Systemctl func(ctx context.Context, args ...string) ([]byte, error)

func Command() Systemctl {
	return func(ctx context.Context, args ...string) ([]byte, error) {
		var stderr bytes.Buffer
		cmd := exec.CommandContext(ctx, "systemctl", append([]string{"--user"}, args...)...)
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			return nil, fmt.Errorf("systemctl --user %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr.String()))
		}
		return out, nil
	}
}

// Unit is a service that runs `Exec serve Args...` with Env, a list of
// KEY=VALUE, in its environment.
type Unit struct {
	Name string
	Exec string
	Args []string
	Env  []string
}

func (u Unit) File() string {
	line := append([]string{u.Exec, "serve"}, u.Args...)
	for i, a := range line {
		line[i] = quote(a)
	}
	var b strings.Builder
	fmt.Fprintf(&b, `# Trireme launches cloud machines for work that waits in Takt.
%s trireme service uninstall removes it, and
# installing again writes it anew, so change a setting in a drop-in, which stays:
#   systemctl --user edit %[2]s
# Its log: journalctl --user -u %[2]s
[Unit]
Description=Trireme: cloud machines for work that waits in Takt
Documentation=https://github.com/zarpay/trireme
After=takt.service

[Service]
Type=simple
WorkingDirectory=~
`, marker, u.Name)
	for _, e := range u.Env {
		fmt.Fprintf(&b, "Environment=%s\n", quote(e))
	}
	fmt.Fprintf(&b, `ExecStart=%s
Restart=on-failure
RestartSec=10

[Install]
WantedBy=default.target
`, strings.Join(line, " "))
	return b.String()
}

// Dir is where systemd looks for the user's own units. Without a home
// folder there is no such place, and a relative path would write the unit
// wherever Trireme runs.
func Dir(getenv func(string) string, home func() (string, error)) (string, error) {
	if dir := getenv("XDG_CONFIG_HOME"); filepath.IsAbs(dir) {
		return filepath.Join(dir, "systemd", "user"), nil
	}
	h, err := home()
	if err != nil {
		return "", fmt.Errorf("finding the folder for systemd user units: %w", err)
	}
	if !filepath.IsAbs(h) {
		return "", fmt.Errorf("finding the folder for systemd user units: the home folder %q is not an absolute path", h)
	}
	return filepath.Join(h, ".config", "systemd", "user"), nil
}

// Install writes u into dir, enables it and starts it, or restarts it if it
// runs already, and returns the unit file's path.
func Install(ctx context.Context, run Systemctl, dir string, u Unit) (string, error) {
	path, err := ownPath(dir, u.Name)
	if err != nil {
		return "", err
	}
	unit := u.Name + ".service"
	out, err := run(ctx, "show", "--property=FragmentPath", "--value", unit)
	if err != nil {
		return "", err
	}
	if other := strings.TrimSpace(string(out)); other != "" && other != path {
		return "", fmt.Errorf("systemd runs %s from %s already; choose another name with --name", unit, other)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(path, []byte(u.File()), 0o644); err != nil {
		return "", err
	}
	for _, args := range [][]string{{"daemon-reload"}, {"enable", unit}, {"restart", unit}} {
		if _, err := run(ctx, args...); err != nil {
			return "", err
		}
	}
	return path, nil
}

// Uninstall stops and disables the unit name in dir and removes its file.
func Uninstall(ctx context.Context, run Systemctl, dir, name string) error {
	path, err := ownPath(dir, name)
	if err != nil {
		return err
	}
	if _, err := os.Stat(path); errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s is not installed: %s does not exist", name, path)
	}
	if _, err := run(ctx, "disable", "--now", name+".service"); err != nil {
		return err
	}
	if err := os.Remove(path); err != nil {
		return err
	}
	_, err = run(ctx, "daemon-reload")
	return err
}

// ownPath is the unit file of name in dir, and refuses one that another
// program wrote.
func ownPath(dir, name string) (string, error) {
	if !validName.MatchString(name) {
		return "", fmt.Errorf("%q is not a unit name: use letters, digits, '-', '_', '.' and '@'", name)
	}
	path := filepath.Join(dir, name+".service")
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return path, nil
	}
	if err != nil {
		return "", err
	}
	if !strings.Contains(string(data), marker) {
		return "", fmt.Errorf("%s exists and Trireme did not write it; choose another name with --name", path)
	}
	return path, nil
}

// quote writes s as one word of a systemd command line or assignment.
func quote(s string) string {
	s = strings.NewReplacer("%", "%%", "$", "$$").Replace(s)
	if !strings.ContainsAny(s, " \t\"'\\;") {
		return s
	}
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"`
}
