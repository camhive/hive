package camera_test

import (
	"testing"
	"time"

	"github.com/camhive/hive/internal/domain/camera"
)

// ADR-0017, decision 10: only a login that the owner enters, or an address,
// makes the Hive forget that the camera took its login with Digest.
func TestOnlyTheOwnersLoginForgetsDigest(t *testing.T) {
	c, err := camera.New(camera.Spec{Name: "Door", Source: camera.Source{Kind: camera.SourceRTSP, Address: "rtsp://admin:pw@10.0.0.9/main"}}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	c.DigestLogin = true
	name, off, sub := "Gate", false, "rtsp://10.0.0.9/sub"
	kept := func(what string, u camera.Camera, err error) {
		t.Helper()
		if err != nil || !u.DigestLogin || u.LoginEntered {
			t.Errorf("%s: Digest %v, entered %v, %v; want it kept", what, u.DigestLogin, u.LoginEntered, err)
		}
	}
	u, err := c.Update(camera.Patch{Name: &name, Enabled: &off, SubStream: &sub}, time.Now())
	kept("name, off and a sub stream", u, err)
	u, err = c.MoveTo("10.0.0.10", time.Now()) // the address search does this too
	kept("moved", u, err)
	u, _ = c.Learn(camera.Identity{Serial: "other"}, time.Now())
	kept("another identity", u, nil)

	same := c.Credentials
	u, err = c.Update(camera.Patch{Credentials: &same}, time.Now())
	if err != nil || u.DigestLogin || !u.LoginEntered {
		t.Errorf("the same login entered again: Digest %v, entered %v, %v; want it forgotten", u.DigestLogin, u.LoginEntered, err)
	}
	if u := c.ForgetDigest(); u.DigestLogin || !u.LoginEntered || !c.DigestLogin {
		t.Errorf("forgotten: %+v (original %+v)", u, c)
	}
}
