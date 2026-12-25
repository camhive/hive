package locate_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/camhive/hive/internal/camsim"
	"github.com/camhive/hive/internal/domain/camera"
	"github.com/camhive/hive/internal/locate"
	"github.com/camhive/hive/internal/onvif"
)

// A device that is asked who it is cannot send the login on (#236).
func TestADeviceThatRedirectsIsNotFollowed(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("another host was asked") }))
	defer other.Close()
	h, _ := camsim.ONVIFHandler(camsim.Config{Redirect: camsim.Redirect{Path: "/onvif/", To: other.URL, Status: http.StatusPermanentRedirect}})
	srv := httptest.NewServer(h)
	defer srv.Close()
	c, err := camera.New(camera.Spec{Name: "Door", Source: camera.Source{Kind: camera.SourceONVIF, Address: srv.URL + "/onvif/device_service"},
		Credentials: camera.Credentials{Username: "admin", Password: "pw"}}, time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := (locate.Credentials{}).Device(t.Context(), c, "127.0.0.1"); !errors.Is(err, onvif.ErrRedirect) {
		t.Errorf("err = %v", err)
	}
}
