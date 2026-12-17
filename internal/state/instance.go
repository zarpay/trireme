package state

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var instancePattern = regexp.MustCompile(`^[a-z0-9]{8,64}$`)

// InstanceID reads this Trireme's instance id from path, and makes one the
// first time. A lost or changed id leaves every machine labelled with the
// old one without an owner, so an unreadable file is an error, not a reason
// to make a new id.
//
// A copy of the state folder, as in a snapshot of the box, would share the
// id and the records with the Trireme it came from, and each would delete
// the other's machines. So the id is kept with host, which a copy does not
// share, and a different host is an error. An empty host skips that check.
func InstanceID(path, host string) (string, error) {
	id, err := instanceID(path)
	if err != nil {
		return "", err
	}
	if err := sameHost(path, host); err != nil {
		return "", err
	}
	return id, nil
}

func instanceID(path string) (string, error) {
	id, err := readInstanceID(path)
	if !errors.Is(err, fs.ErrNotExist) {
		return id, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", fmt.Errorf("creating state folder: %w", err)
	}
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if errors.Is(err, fs.ErrExist) {
		return readInstanceID(path)
	}
	if err != nil {
		return "", fmt.Errorf("writing the instance id: %w", err)
	}
	id = hex.EncodeToString(buf)
	if _, err := f.WriteString(id + "\n"); err != nil {
		f.Close()
		return "", fmt.Errorf("writing the instance id to %s: %w", path, err)
	}
	if err := f.Close(); err != nil {
		return "", fmt.Errorf("writing the instance id to %s: %w", path, err)
	}
	return id, nil
}

func readInstanceID(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(data))
	if !instancePattern.MatchString(id) {
		return "", fmt.Errorf("%s holds no instance id: restore it from a backup, as machines carry the id Trireme had", path)
	}
	return id, nil
}

// sameHost compares host with the one kept beside the id at path, and
// keeps host there the first time.
func sameHost(path, host string) error {
	if host == "" {
		return nil
	}
	dir := filepath.Dir(path)
	kept := filepath.Join(dir, "host-id")
	data, err := os.ReadFile(kept)
	if errors.Is(err, fs.ErrNotExist) {
		if err := os.WriteFile(kept, []byte(host+"\n"), 0o644); err != nil {
			return fmt.Errorf("writing the host id: %w", err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("reading the host id: %w", err)
	}
	if was := strings.TrimSpace(string(data)); was != host {
		return fmt.Errorf("%s was made on another host (machine id %s, this one is %s): it is a copy, and its machines belong to the Trireme it was copied from. "+
			"So that this Trireme gets its own id and records, remove %s, %s and %s",
			dir, was, host, path, kept, filepath.Join(dir, "trireme.db"))
	}
	return nil
}
