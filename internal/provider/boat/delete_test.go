package boat_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/zarpay/trireme/internal/provider"
	"github.com/zarpay/trireme/internal/provider/boat"
)

type redirect struct{ target *url.URL }

func (r redirect) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.URL.Scheme = r.target.Scheme
	req.URL.Host = r.target.Host
	return http.DefaultTransport.RoundTrip(req)
}

func TestDelete_OnlyMachinesWithBothLabels(t *testing.T) {
	tests := []struct {
		name    string
		labels  string
		deletes bool
	}{
		{"both labels", `{"trireme.user": "hans", "trireme.host": "box"}`, true},
		{"no labels", `{}`, false},
		{"only the user", `{"trireme.user": "hans"}`, false},
		{"another host", `{"trireme.user": "hans", "trireme.host": "laptop"}`, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			deleted := false
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/sandboxes/bx_1":
					w.Write([]byte(`{"ok": true, "sandbox": {"id": "bx_1", "name": "trireme-hans-x", "state": "ready", "labels": ` + tt.labels + `}}`))
				case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/sandboxes/bx_1":
					if r.Header.Get("X-Ascii-Confirm-Delete") != "bx_1" {
						http.Error(w, `{"message": "confirm"}`, http.StatusConflict)
						return
					}
					deleted = true
					w.WriteHeader(http.StatusAccepted)
					w.Write([]byte(`{"ok": true}`))
				default:
					http.NotFound(w, r)
				}
			}))
			defer server.Close()
			target, err := url.Parse(server.URL)
			if err != nil {
				t.Fatal(err)
			}
			p := boat.New(boat.Options{Token: "boat_x", Client: &http.Client{Transport: redirect{target}}, User: "hans", Host: "box", CLI: "boat"})

			err = p.Delete(context.Background(), provider.Machine{ID: "bx_1", Name: "trireme-hans-x"})

			if deleted != tt.deletes {
				t.Errorf("deleted = %v, want %v (err %v)", deleted, tt.deletes, err)
			}
			if !tt.deletes && !errors.Is(err, provider.ErrNotOwned) {
				t.Errorf("error = %v, want ErrNotOwned", err)
			}
			if tt.deletes && err != nil {
				t.Errorf("error = %v", err)
			}
		})
	}
}
