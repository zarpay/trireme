package boat_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zarpay/trireme/internal/provider"
	"github.com/zarpay/trireme/internal/provider/boat"
)

var me = provider.Owner{User: "hans", Host: "box", Instance: "i1"}

// fakeBoat answers Boat's API with handle and notes each request as
// "METHOD /path body".
type fakeBoat struct {
	mu       sync.Mutex
	requests []string
}

func (f *fakeBoat) open(t *testing.T, handle func(w http.ResponseWriter, r *http.Request)) *boat.Provider {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		f.mu.Lock()
		f.requests = append(f.requests, strings.TrimSpace(r.Method+" "+r.URL.Path+" "+string(body)))
		f.mu.Unlock()
		handle(w, r)
	}))
	t.Cleanup(server.Close)
	target, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	return boat.New(boat.Options{Token: "boat_x", Client: &http.Client{Transport: redirect{target}}, Owner: me, CLI: "boat"})
}

func (f *fakeBoat) sent(prefix string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := []string{}
	for _, r := range f.requests {
		if strings.HasPrefix(r, prefix) {
			out = append(out, r)
		}
	}
	return out
}

func TestLaunch_DeletesASandboxThatLacksItsLabels(t *testing.T) {
	f := &fakeBoat{}
	p := f.open(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/sandboxes":
			w.Write([]byte(`{"ok": true, "sandbox": {"id": "bx_1", "name": "trireme-hans-x", "state": "provisioning", "labels": {"trireme.user": "hans"}}}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/sandboxes/bx_1":
			w.WriteHeader(http.StatusAccepted)
			w.Write([]byte(`{"ok": true}`))
		default:
			http.NotFound(w, r)
		}
	})

	m, err := p.Launch(context.Background(), provider.Spec{Type: "small", Name: "trireme-hans-x", Labels: me.Labels()})

	if err == nil || !strings.Contains(err.Error(), "trireme.instance:i1") {
		t.Errorf("error = %v, want it to name the labels it needs", err)
	}
	if m.ID != "" {
		t.Errorf("machine = %+v, want none left to delete", m)
	}
	if got := f.sent("DELETE"); len(got) != 1 {
		t.Errorf("deletes = %v, want the sandbox deleted", got)
	}
}

func TestAlive_AsksBoatByID(t *testing.T) {
	tests := []struct {
		name   string
		status int
		state  string
		want   bool
	}{
		{"running", http.StatusOK, "running", true},
		{"idle", http.StatusOK, "idle", true},
		{"still provisioning", http.StatusOK, "provisioning", true},
		{"stopped at its TTL", http.StatusOK, "archived", false},
		{"lost its machine", http.StatusOK, "error", false},
		{"deleted", http.StatusNotFound, "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := (&fakeBoat{}).open(t, func(w http.ResponseWriter, r *http.Request) {
				if tt.status != http.StatusOK {
					http.Error(w, `{"message": "not found"}`, tt.status)
					return
				}
				w.Write([]byte(`{"ok": true, "sandbox": {"id": "bx_1", "state": "` + tt.state + `"}}`))
			})
			got, err := p.Alive(context.Background(), provider.Machine{ID: "bx_1"})
			if err != nil || got != tt.want {
				t.Errorf("Alive = %v, %v; want %v", got, err, tt.want)
			}
		})
	}
}

func TestAlive_FailsWhenBoatDoesNotAnswer(t *testing.T) {
	p := (&fakeBoat{}).open(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"message": "down"}`, http.StatusBadGateway)
	})
	if alive, err := p.Alive(context.Background(), provider.Machine{ID: "bx_1"}); err == nil {
		t.Errorf("Alive = %v without an error, want the error so that nothing is dropped", alive)
	}
}

func TestKeepAlive_SetsTheTTLFromNow(t *testing.T) {
	f := &fakeBoat{}
	p := f.open(t, func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"ok": true, "sandbox": {"id": "bx_1", "state": "running"}}`))
	})
	if err := p.KeepAlive(context.Background(), provider.Machine{ID: "bx_1"}, 2*time.Hour); err != nil {
		t.Fatal(err)
	}
	got := f.sent("PATCH /api/v1/sandboxes/bx_1")
	if len(got) != 1 {
		t.Fatalf("requests = %v", f.requests)
	}
	var body map[string]any
	if err := json.Unmarshal([]byte(strings.TrimPrefix(got[0], "PATCH /api/v1/sandboxes/bx_1 ")), &body); err != nil {
		t.Fatal(err)
	}
	if body["ttlSeconds"] != float64(7200) {
		t.Errorf("body = %v, want ttlSeconds 7200", body)
	}
}
