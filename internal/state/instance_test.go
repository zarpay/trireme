package state_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/zarpay/trireme/internal/state"
)

func TestInstanceID(t *testing.T) {
	t.Run("kept", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "trireme", "instance-id")
		first, err := state.InstanceID(path)
		if err != nil {
			t.Fatal(err)
		}
		again, err := state.InstanceID(path)
		if err != nil {
			t.Fatal(err)
		}
		if first == "" || again != first {
			t.Errorf("InstanceID = %q, then %q; want one id kept", first, again)
		}
		other, err := state.InstanceID(filepath.Join(t.TempDir(), "instance-id"))
		if err != nil {
			t.Fatal(err)
		}
		if other == first {
			t.Errorf("InstanceID of another folder = %q, want a new id", other)
		}
	})
	t.Run("broken file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "instance-id")
		if err := os.WriteFile(path, []byte("\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if id, err := state.InstanceID(path); err == nil {
			t.Errorf("InstanceID = %q, want an error", id)
		}
	})
}
