package boat_test

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/zarpay/trireme/internal/config"
	"github.com/zarpay/trireme/internal/jobsystem"
	"github.com/zarpay/trireme/internal/jobsystem/takt"
	"github.com/zarpay/trireme/internal/provider"
	"github.com/zarpay/trireme/internal/provider/boat"
)

func TestLive(t *testing.T) {
	if os.Getenv("TRIREME_LIVE") != "1" {
		t.Skip("set TRIREME_LIVE=1 to launch a real Boat machine")
	}
	dirs, err := config.XDG()
	if err != nil {
		t.Fatal(err)
	}
	token, err := boat.Token(dirs.Config)
	if err != nil {
		t.Skipf("no Boat credentials: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute)
	defer cancel()
	jobs := takt.New(takt.Command())
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	owner := provider.Owner{User: "trireme-live-test", Host: host, Instance: strings.ToLower(rand.Text()[:12])}
	p := boat.New(boat.Options{
		Org:    os.Getenv("TRIREME_LIVE_BOAT_ORG"),
		Token:  token,
		Client: &http.Client{Timeout: 30 * time.Second},
		Owner:  owner,
		Log:    t.Output(),
	})
	labels := owner.Labels()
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
	t.Logf("labels of %s in Boat's create answer: %v", m.ID, m.Labels)
	for k, v := range labels {
		if m.Labels[k] != v {
			t.Errorf("label %s of %s = %q, want %q", k, m.ID, m.Labels[k], v)
		}
	}
	if alive, err := p.Alive(ctx, m); err != nil || !alive {
		t.Errorf("alive = %v, %v; want true", alive, err)
	}
	before := lifetime(ctx, t, token, m.ID)
	t.Logf("before KeepAlive: %s", before)
	if err := p.KeepAlive(ctx, m, 3*time.Hour); err != nil {
		t.Fatalf("keep alive: %v", err)
	}
	extended := time.Now()
	after := lifetime(ctx, t, token, m.ID)
	t.Logf("after KeepAlive: %s", after)
	if after.TTLSeconds == nil || *after.TTLSeconds != int((3*time.Hour).Seconds()) {
		t.Errorf("ttlSeconds = %v, want 10800", after.TTLSeconds)
	}
	if after.ArchiveAfter == nil || after.ArchiveAfter.Sub(extended.Add(3*time.Hour)).Abs() > time.Minute {
		t.Errorf("archiveAfter = %v, want about %v", after.ArchiveAfter, extended.Add(3*time.Hour))
	}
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
	online := slices.ContainsFunc(workers, func(w jobsystem.Worker) bool { return w.Name == name && w.Online })
	if !online {
		t.Fatalf("%s is not an online worker: %+v", name, workers)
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
	deleted := m
	m = provider.Machine{}
	for range 30 {
		alive, err := p.Alive(ctx, deleted)
		has, hasErr := p.HasName(ctx, name)
		if err == nil && !alive && hasErr == nil && !has {
			t.Logf("deleted %s: alive = false", deleted.ID)
			return
		}
		time.Sleep(2 * time.Second)
	}
	t.Errorf("%s (%s) is still alive or listed after its delete", name, deleted.ID)
}

type sandboxLifetime struct {
	State        string     `json:"state"`
	TTLSeconds   *int       `json:"ttlSeconds"`
	ArchiveAfter *time.Time `json:"archiveAfter"`
}

func (l sandboxLifetime) String() string {
	ttl := "null"
	if l.TTLSeconds != nil {
		ttl = strconv.Itoa(*l.TTLSeconds)
	}
	return fmt.Sprintf("state %s, ttlSeconds %s, archiveAfter %v", l.State, ttl, l.ArchiveAfter)
}

func lifetime(ctx context.Context, t *testing.T, token, id string) sandboxLifetime {
	t.Helper()
	u := "https://boat.dev/api/v1/sandboxes/" + id + "?org=" + url.QueryEscape(os.Getenv("TRIREME_LIVE_BOAT_ORG"))
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var got struct {
		Sandbox sandboxLifetime `json:"sandbox"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
		t.Fatalf("reading %s: %s: %v", id, resp.Status, err)
	}
	return got.Sandbox
}
