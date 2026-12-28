package video

import (
	"context"
	"errors"
	"testing"

	"github.com/camhive/hive/internal/pull"
)

// The engine lists a path that nobody publishes to, or does not know it:
// either way a source of the Hive says why, and another one is not found.
func TestStatusOfAPathWithoutAPublisher(t *testing.T) {
	m, _ := running(t, func(call string) string {
		if call != "GET paths/get/listed/main" {
			return "404"
		}
		return `{"name":"listed/main","ready":false}`
	})
	h := &pullHandle{}
	h.failure.Store(&pull.Failure{Reason: pull.LoginRefused})
	h.inClear.Store(true)
	m.pulls["listed/main"], m.pulls["unlisted/main"] = h, h
	h.cancel, h.done = func() {}, make(chan struct{})
	close(h.done)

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
