package boat_test

import (
	"context"
	"crypto/rand"
	"net/http"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/zarpay/trireme/internal/config"
	"github.com/zarpay/trireme/internal/jobsystem"
	"github.com/zarpay/trireme/internal/jobsystem/takt"
	"github.com/zarpay/trireme/internal/provider"
	"github.com/zarpay/trireme/internal/provider/boat"
)

type testLog struct{ t *testing.T }

func (l testLog) Write(p []byte) (int, error) {
	l.t.Log(strings.TrimSpace(string(p)))
	return len(p), nil
}

// TestLive_LaunchEnlistRetire runs against real Boat and the local Takt
// coordinator, and costs a few cents. Run it with TRIREME_LIVE=1, and
// TRIREME_LIVE_BOAT_ORG to bill an organization.
func TestLive_LaunchEnlistRetire(t *testing.T) {
	if os.Getenv("TRIREME_LIVE") != "1" {
		t.Skip("set TRIREME_LIVE=1 to launch a real Boat machine")
	}
	token, err := boat.Token(config.Home())
	if err != nil {
		t.Skipf("no Boat credentials: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	jobs, err := takt.New(ctx, takt.Command("takt"))
	if err != nil {
		t.Fatal(err)
	}
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	p := boat.New(boat.Options{
		Org:    os.Getenv("TRIREME_LIVE_BOAT_ORG"),
		Token:  token,
		Client: &http.Client{Timeout: 30 * time.Second},
		User:   "trireme-live-test",
		Host:   host,
		Log:    testLog{t},
	})
	labels := map[string]string{provider.LabelUser: "trireme-live-test", provider.LabelHost: host}
	name := "trireme-live-" + strings.ToLower(rand.Text()[:6])

	var m provider.Machine
	t.Cleanup(func() {
		cleanup, done := context.WithTimeout(context.Background(), 3*time.Minute)
		defer done()
		if err := jobs.Retire(cleanup, name); err != nil && !strings.Contains(err.Error(), "no machine") {
			t.Logf("takt remove %s: %v", name, err)
		}
		if m.ID != "" {
			if err := p.Delete(cleanup, m); err != nil {
				t.Errorf("could not delete %s (%s): delete it by hand: %v", name, m.ID, err)
			}
		}
		p.Close()
	})

	m, err = p.Launch(ctx, provider.Spec{Type: "small", Name: name, Labels: labels})
	if err != nil {
		t.Fatalf("launch: %v", err)
	}
	t.Logf("launched %s as %s", name, m.ID)
	if err := p.Connect(ctx, m, jobs.CoordinatorPort()); err != nil {
		t.Fatalf("connect: %v", err)
	}
	shell := func(ctx context.Context, script string) ([]byte, error) { return p.Run(ctx, m, script) }
	if err := jobs.Enlist(ctx, name, shell); err != nil {
		t.Fatalf("enlist: %v", err)
	}
	workers, err := jobs.Workers(ctx)
	if err != nil {
		t.Fatal(err)
	}
	ready := slices.ContainsFunc(workers, func(w jobsystem.Worker) bool { return w.Name == name && w.State == "ready" && w.Online })
	if !ready {
		t.Fatalf("%s is not a ready worker: %+v", name, workers)
	}

	listed, err := p.List(ctx, labels)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(listed, func(x provider.Machine) bool { return x.ID == m.ID }) {
		t.Errorf("listing by label misses %s: %+v", m.ID, listed)
	}

	if err := jobs.Retire(ctx, name); err != nil {
		t.Fatalf("retire: %v", err)
	}
	if err := p.Delete(ctx, m); err != nil {
		t.Fatalf("delete: %v", err)
	}
	deleted := m.ID
	m = provider.Machine{}
	for range 30 {
		if has, err := p.HasName(ctx, name); err == nil && !has {
			t.Logf("deleted %s", deleted)
			return
		}
		time.Sleep(2 * time.Second)
	}
	t.Errorf("%s (%s) is still listed after its delete", name, deleted)
}
