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

func InstanceID(path string) (string, error) {
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return newInstanceID(path)
	}
	if err != nil {
		return "", fmt.Errorf("reading the instance id: %w", err)
	}
	id := strings.TrimSpace(string(data))
	if !instancePattern.MatchString(id) {
		return "", fmt.Errorf("%s holds no instance id: restore it from a backup, as machines carry the id Trireme had", path)
	}
	return id, nil
}

func newInstanceID(path string) (string, error) {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	id := hex.EncodeToString(buf)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return "", fmt.Errorf("creating state folder: %w", err)
	}
	if err := os.WriteFile(path, []byte(id+"\n"), 0o644); err != nil {
		return "", fmt.Errorf("writing the instance id: %w", err)
	}
	return id, nil
}
