package state_test

import (
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/zarpay/trireme/internal/state"
)

func TestLock_LetsOneTriremeAtATime(t *testing.T) {
	path := filepath.Join(t.TempDir(), "trireme", "trireme.lock")
	unlock, err := state.Lock(path)
	if err != nil {
		t.Fatal(err)
	}

	_, err = state.Lock(path)
	if err == nil || !strings.Contains(err.Error(), "pid "+strconv.Itoa(os.Getpid())) {
		t.Fatalf("second lock = %v, want it refused, naming the holder", err)
	}

	if err := unlock(); err != nil {
		t.Fatal(err)
	}
	unlock, err = state.Lock(path)
	if err != nil {
		t.Fatalf("lock after unlock = %v", err)
	}
	if err := unlock(); err != nil {
		t.Fatal(err)
	}
}
