package store_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/camhive/hive/internal/domain/camera"
	"github.com/camhive/hive/internal/store"
)

// ADR-0017, decision 10: that a camera took its login with Digest survives a
// restart and everything but the owner's new address or login.
func TestADigestLoginIsRememberedUntilTheOwnerEntersOne(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "hive.db")
	var s *store.Store
	restart := func() {
		t.Helper()
		if s != nil {
			_ = s.Close()
		}
		var err error
		if s, err = store.Open(ctx, path, make([]byte, 32)); err != nil {
			t.Fatal(err)
		}
	}
	restart()
	defer func() { _ = s.Close() }()
	c, other := sample(t, "Front"), sample(t, "Yard")
	get := func(id camera.ID) camera.Camera {
		t.Helper()
		got, err := s.Cameras().Get(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	put := func(c camera.Camera) {
		t.Helper()
		if err := s.Cameras().Put(ctx, c); err != nil {
			t.Fatal(err)
		}
	}
	remember := func(id camera.ID, epoch int) {
		t.Helper()
		if err := s.Cameras().RememberDigest(ctx, id, epoch); err != nil {
			t.Fatal(err)
		}
	}
	want := func(when string, digest bool) {
		t.Helper()
		if got := get(c.ID).DigestLogin; got != digest {
			t.Fatalf("%s: Digest remembered %v, want %v", when, got, digest)
		}
	}
	put(c)
	put(other)
	want("new", false)

	stale := get(c.ID) // read by a request that ends after the camera's login
	remember(c.ID, stale.LoginEpoch)
	remember(c.ID, stale.LoginEpoch) // the sub stream too
	restart()
	want("after a restart", true)
	if get(other.ID).DigestLogin {
		t.Fatal("remembered for another camera")
	}
	stale.Name = "Gate"
	put(stale)
	want("renamed by a request from before", true)
	moved, err := get(c.ID).MoveTo("10.0.0.10", time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Cameras().SetAddress(ctx, moved); err != nil {
		t.Fatal(err)
	}
	if err := s.Cameras().SetIdentity(ctx, c.ID, camera.Identity{Serial: "x"}, camera.NetworkLocal); err != nil {
		t.Fatal(err)
	}
	want("found at another address", true)
	if list, err := s.Cameras().List(ctx); err != nil || !list[0].DigestLogin {
		t.Fatalf("list: %+v, %v", list, err)
	}

	before := get(c.ID)
	put(before.ForgetDigest())
	want("the owner entered a login", false)
	remember(c.ID, before.LoginEpoch)
	want("a late answer to the login before", false)
	remember(c.ID, before.LoginEpoch+1)
	restart()
	want("the new login was taken with Digest", true)
	remember(c.ID, before.LoginEpoch)
	want("and then a late answer to the login before", true)
}

// Two requests read a Camera and write it one after the other. Whether the
// owner has entered a login is no matter of which of them writes last.
func TestARequestFromBeforeTheOwnersLoginSaysNothingAboutDigest(t *testing.T) {
	for name, tc := range map[string]struct {
		before, after bool // Digest is remembered: before the owner's entry, and with the new login
		late          func(camera.Camera) camera.Camera
		want          bool
	}{
		"a rename leaves the memory of the new login":       {late: renamed, after: true, want: true},
		"a rename does not bring back what the owner ended": {late: renamed, before: true, want: false},
		"a second login ends what the first one's gave":     {late: camera.Camera.ForgetDigest, after: true, want: false},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			cams := open(t).Cameras()
			c := sample(t, "Front")
			get := func() camera.Camera {
				t.Helper()
				got, err := cams.Get(ctx, c.ID)
				if err != nil {
					t.Fatal(err)
				}
				return got
			}
			do := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			do(cams.Put(ctx, c))
			if tc.before {
				do(cams.RememberDigest(ctx, c.ID, get().LoginEpoch))
			}
			stale := get()
			do(cams.Put(ctx, get().ForgetDigest()))
			if tc.after {
				do(cams.RememberDigest(ctx, c.ID, get().LoginEpoch))
			}
			do(cams.Put(ctx, tc.late(stale)))
			if got := get(); got.DigestLogin != tc.want || got.LoginEpoch <= stale.LoginEpoch {
				t.Fatalf("remembered %v, want %v; epoch %d after %d", got.DigestLogin, tc.want, got.LoginEpoch, stale.LoginEpoch)
			}
		})
	}
}

func renamed(c camera.Camera) camera.Camera {
	c.Name = "Gate"
	return c
}
