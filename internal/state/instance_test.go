package state_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zarpay/trireme/internal/state"
)

func TestInstanceID_IsMadeOnceAndKept(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trireme", "instance-id")
	first, err := state.InstanceID(path, "")
	if err != nil {
		t.Fatal(err)
	}
	again, err := state.InstanceID(path, "")
	if err != nil {
		t.Fatal(err)
	}
	if first == "" || again != first {
		t.Errorf("ids = %q then %q, want one id kept", first, again)
	}

	other, err := state.InstanceID(filepath.Join(t.TempDir(), "instance-id"), "")
	if err != nil {
		t.Fatal(err)
	}
	if other == first {
		t.Errorf("two state folders got the same id %q", first)
	}
}

func TestInstanceID_RefusesABrokenFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "instance-id")
	if err := os.WriteFile(path, []byte("\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if id, err := state.InstanceID(path, ""); err == nil {
		t.Errorf("id = %q, want an error rather than a new id", id)
	}
}

func TestInstanceID_RefusesACopyFromAnotherHost(t *testing.T) {
	path := filepath.Join(t.TempDir(), "instance-id")
	first, err := state.InstanceID(path, "host-a")
	if err != nil {
		t.Fatal(err)
	}
	if again, err := state.InstanceID(path, "host-a"); err != nil || again != first {
		t.Fatalf("id on its own host = %q, %v; want %q", again, err, first)
	}
	if again, err := state.InstanceID(path, ""); err != nil || again != first {
		t.Errorf("id without a host id = %q, %v; want %q and no check", again, err, first)
	}

	_, err = state.InstanceID(path, "host-b")
	if err == nil {
		t.Fatal("a copy on another host got the id")
	}
	for _, want := range []string{"another host", path, "host-id", "trireme.db"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
	if again, err := state.InstanceID(path, "host-a"); err != nil || again != first {
		t.Errorf("id after a refused copy = %q, %v; want it unchanged", again, err)
	}
}
