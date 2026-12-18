package boat_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/zarpay/trireme/internal/provider"
	"github.com/zarpay/trireme/internal/provider/boat"
)

var me = provider.Owner{User: "hans", Host: "box", Instance: "i1"}

type redirect struct{ target *url.URL }

func (r redirect) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.URL.Scheme = r.target.Scheme
	req.URL.Host = r.target.Host
	return http.DefaultTransport.RoundTrip(req)
}

type fakeBoat struct {
	mu       sync.Mutex
	requests []string
}

func (f *fakeBoat) sent() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.requests)
}

func newFakeBoat(t *testing.T, handle http.HandlerFunc) (*boat.Provider, *fakeBoat) {
	t.Helper()
	f := &fakeBoat{}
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
	p := boat.New(boat.Options{Token: "boat_x", Client: &http.Client{Transport: redirect{target}}, Owner: me, CLI: "true"})
	return p, f
}

func TestProvider_Launch(t *testing.T) {
	p, f := newFakeBoat(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			w.Write([]byte(`{"sandbox": {"id": "bx_1", "name": "trireme-hans-x", "state": "provisioning", "labels": {"trireme.user": "hans"}}}`))
		case http.MethodDelete:
			w.WriteHeader(http.StatusAccepted)
		default:
			http.NotFound(w, r)
		}
	})

	m, err := p.Launch(context.Background(), provider.Spec{Type: "small", Name: "trireme-hans-x", Labels: me.Labels()})

	if err == nil || !strings.Contains(err.Error(), "trireme.instance:i1") {
		t.Errorf("Launch() error = %v, want it to name the missing labels", err)
	}
	if m.ID != "" {
		t.Errorf("Launch() = %+v, want no machine", m)
	}
	if got := f.sent(); len(got) != 2 || got[1] != "DELETE /api/v1/sandboxes/bx_1" {
		t.Errorf("requests = %v, want the sandbox deleted", got)
	}
}

func TestProvider_LaunchWaitsForRestore(t *testing.T) {
	gets := 0
	p, f := newFakeBoat(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPost:
			w.Write([]byte(`{"sandbox": {"id": "bx_1", "name": "trireme-hans-x", "state": "provisioning", "labels": {"trireme.user": "hans", "trireme.host": "box", "trireme.instance": "i1"}}}`))
		case http.MethodGet:
			gets++
			w.Write([]byte(`{"sandbox": {"id": "bx_1", "state": "ready", "hydrated": ` + strconv.FormatBool(gets > 1) + `}}`))
		default:
			http.NotFound(w, r)
		}
	})

	m, err := p.Launch(context.Background(), provider.Spec{Type: "small", Name: "trireme-hans-x", Labels: me.Labels()})

	if err != nil {
		t.Fatalf("Launch() error = %v", err)
	}
	if m.ID != "bx_1" {
		t.Errorf("Launch() = %+v, want bx_1", m)
	}
	if got := f.sent(); len(got) != 3 {
		t.Errorf("requests = %v, want the sandbox read until its disk is restored", got)
	}
}

func TestProvider_Alive(t *testing.T) {
	tests := []struct {
		name    string
		status  int
		state   string
		want    bool
		wantErr bool
	}{
		{name: "running", status: http.StatusOK, state: "running", want: true},
		{name: "idle", status: http.StatusOK, state: "idle", want: true},
		{name: "provisioning", status: http.StatusOK, state: "provisioning", want: true},
		{name: "archived", status: http.StatusOK, state: "archived"},
		{name: "error", status: http.StatusOK, state: "error"},
		{name: "not found", status: http.StatusNotFound},
		{name: "boat down", status: http.StatusBadGateway, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, _ := newFakeBoat(t, func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.status)
				w.Write([]byte(`{"sandbox": {"id": "bx_1", "state": "` + tt.state + `"}}`))
			})
			got, err := p.Alive(context.Background(), provider.Machine{ID: "bx_1"})
			if got != tt.want || (err != nil) != tt.wantErr {
				t.Errorf("Alive() = %v, %v; want %v, error %v", got, err, tt.want, tt.wantErr)
			}
		})
	}
}

func TestProvider_KeepAlive(t *testing.T) {
	p, f := newFakeBoat(t, func(w http.ResponseWriter, r *http.Request) {})
	if err := p.KeepAlive(context.Background(), provider.Machine{ID: "bx_1"}, 2*time.Hour); err != nil {
		t.Fatal(err)
	}
	want := []string{`PATCH /api/v1/sandboxes/bx_1 {"ttlSeconds":7200}`}
	if got := f.sent(); !slices.Equal(got, want) {
		t.Errorf("requests = %v, want %v", got, want)
	}
}

func TestProvider_Delete(t *testing.T) {
	tests := []struct {
		name   string
		labels string
		want   error
	}{
		{name: "owned", labels: `{"trireme.user": "hans", "trireme.host": "box", "trireme.instance": "i1"}`},
		{name: "no labels", labels: `{}`, want: provider.ErrNotOwned},
		{name: "user only", labels: `{"trireme.user": "hans"}`, want: provider.ErrNotOwned},
		{name: "other host", labels: `{"trireme.user": "hans", "trireme.host": "laptop", "trireme.instance": "i1"}`, want: provider.ErrNotOwned},
		{name: "no instance", labels: `{"trireme.user": "hans", "trireme.host": "box"}`, want: provider.ErrNotOwned},
		{name: "other instance", labels: `{"trireme.user": "hans", "trireme.host": "box", "trireme.instance": "i2"}`, want: provider.ErrNotOwned},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deleted := false
			p, _ := newFakeBoat(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.Method {
				case http.MethodGet:
					w.Write([]byte(`{"sandbox": {"id": "bx_1", "state": "ready", "labels": ` + tt.labels + `}}`))
				case http.MethodDelete:
					deleted = r.Header.Get("X-Ascii-Confirm-Delete") == "bx_1"
					w.WriteHeader(http.StatusAccepted)
				}
			})
			err := p.Delete(context.Background(), provider.Machine{ID: "bx_1", Name: "trireme-hans-x"})
			if !errors.Is(err, tt.want) || deleted != (tt.want == nil) {
				t.Errorf("Delete() = %v, deleted %v; want %v", err, deleted, tt.want)
			}
		})
	}
}
