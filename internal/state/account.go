package state

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"

	"github.com/zarpay/trireme/internal/config"
)

func SaveAccount(path string, account config.Boat) error {
	data, err := json.Marshal(account)
	if err != nil {
		return fmt.Errorf("encoding the Boat account: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("creating state folder: %w", err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".account-*.json")
	if err != nil {
		return fmt.Errorf("saving the Boat account: %w", err)
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return fmt.Errorf("saving the Boat account: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("saving the Boat account: %w", err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return fmt.Errorf("saving the Boat account: %w", err)
	}
	return nil
}

func LastAccount(path string) (config.Boat, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return config.Boat{}, err
	}
	var account config.Boat
	if err := json.Unmarshal(data, &account); err != nil {
		return config.Boat{}, fmt.Errorf("reading %s: %w", path, err)
	}
	return account, nil
}
