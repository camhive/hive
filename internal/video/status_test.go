package video

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/camhive/hive/internal/pull"
)

// The engine lists a path that nobody publishes to, or does not know it:
// either way a source of the Hive says why, and another one is not found.
func TestStatusOfAPathWithoutAPublisher(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v3/paths/get/listed/main" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"name":"listed/main","ready":false}`))
	}))
	defer srv.Close()
	host, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	apiPort, _ := strconv.Atoi(port)
	h := &pullHandle{}
	h.failure.Store(&pull.Failure{Reason: pull.LoginRefused})
	h.inClear.Store(true)
	m := &MediaMTX{MediaMTXConfig: MediaMTXConfig{Host: host, APIPort: apiPort}, client: srv.Client(), proc: &process{},
		pulls: map[string]*pullHandle{"listed/main": h, "unlisted/main": h}}

	for _, cam := range []CameraID{"listed", "unlisted"} {
		st, err := m.Status(context.Background(), cam, Main)
		if err != nil || st.Ready || st.Failure == nil || st.Failure.Reason != pull.LoginRefused || !st.LoginInClear {
			t.Errorf("%s: %+v, %v; want not ready, %s, the login in clear", cam, st, err, pull.LoginRefused)
		}
	}
	if _, err := m.Status(context.Background(), "ghost", Main); !errors.Is(err, ErrNotFound) {
		t.Errorf("ghost: %v, want ErrNotFound", err)
	}
}
