package onvif

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// The limits of ADR-0025, decision 2.
const (
	// MaxSnapshot is the largest snapshot in bytes.
	MaxSnapshot = 4 << 20

	maxSnapshotURL = 2048
	askSnapshotIn  = 10 * time.Second // for the URL
	getSnapshotIn  = 5 * time.Second  // for the picture, its last byte included
)

// Why there is no picture, as are ErrRedirect and ErrUnauthorized; any other
// error is a camera that did not answer as it should this time.
var (
	ErrNoSnapshot      = errors.New("onvif: the camera has no snapshot")
	ErrSnapshotAddress = errors.New("onvif: the camera's URL for the snapshot is refused")
	ErrSnapshotSize    = fmt.Errorf("onvif: the snapshot is larger than %d MiB", MaxSnapshot>>20)
	ErrSnapshotSlow    = errors.New("onvif: the snapshot did not arrive in time")
	ErrSnapshotBasic   = errors.New("onvif: the camera wants the password in clear for the snapshot, and has taken the login with Digest before")
)

// Snapshots fetches the current picture of one camera profile as a JPEG. The
// camera is not trusted: whatever URL it gives, the request and the login go
// to its own address, never through a redirect or a proxy, and size and time
// are bounded. No error names the URL or the login.
type Snapshots struct {
	soap    *Client
	profile string
	noBasic func() bool
	getIn   time.Duration

	mu    sync.Mutex // one request at a time
	url   string     // kept while it works; "": ask the camera
	once  bool       // the camera said that url serves one connection
	login *login     // what the camera asked for last; nil: nothing
}

// NewSnapshots makes the Snapshots of a profile of the camera with this
// device service address. noBasic is asked each time before the password would
// go out in clear, and forbids it (ADR-0017, decision 10).
func NewSnapshots(deviceXAddr string, creds Credentials, profile string, noBasic func() bool) *Snapshots {
	return &Snapshots{soap: NewClient(deviceXAddr, creds), profile: profile, noBasic: noBasic, getIn: getSnapshotIn}
}

// Close drops the connection that is kept for the next picture.
func (s *Snapshots) Close() { s.soap.http.CloseIdleConnections() }

// Fetch returns the camera's current picture as it sent it, at most
// MaxSnapshot bytes. Whether it is a picture the caller must see. It takes at
// most 20 s: 5 for a kept URL that fails, 10 for a new one and 5 for that.
func (s *Snapshots) Fetch(ctx context.Context) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := s.url != ""
	picture, err := s.fetch(ctx)
	if kept && errors.As(err, new(statusError)) { // the URL may have changed
		picture, err = s.fetch(ctx)
	}
	if status := statusError(0); errors.As(err, &status) {
		switch {
		case status == http.StatusForbidden: // this user may not, or is locked
			return nil, ErrUnauthorized
		case status.nothingThere():
			return nil, ErrNoSnapshot
		}
	}
	return picture, err
}

// fetch gets a picture from the kept URL, or asks for one first.
func (s *Snapshots) fetch(ctx context.Context) ([]byte, error) {
	if s.url == "" {
		if err := s.ask(ctx); err != nil {
			return nil, withoutURL(err)
		}
	}
	picture, err := s.get(ctx)
	if err != nil || s.once {
		s.url = ""
	}
	return picture, withoutURL(err)
}

// ask calls GetSnapshotUri.
func (s *Snapshots) ask(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, askSnapshotIn)
	defer cancel()
	media, err := s.soap.mediaXAddr(ctx)
	if err != nil {
		return err
	}
	var out struct {
		URI  string `xml:"MediaUri>Uri"`
		Once bool   `xml:"MediaUri>InvalidAfterConnect"`
	}
	body := `<trt:GetSnapshotUri xmlns:trt="` + nsMedia + `"><trt:ProfileToken>` + xmlEscape(s.profile) + `</trt:ProfileToken></trt:GetSnapshotUri>`
	err = s.soap.call(ctx, media, body, "GetSnapshotUriResponse", &out)
	if errors.As(err, new(*Fault)) || err == nil && strings.TrimSpace(out.URI) == "" {
		return ErrNoSnapshot
	}
	if err != nil {
		return err
	}
	s.url, err = snapshotURL(s.soap.device, strings.TrimSpace(out.URI))
	s.once = out.Once
	return err
}

// snapshotURL makes the URL to fetch of the one the camera gave: onCamera, on
// the port of its device address or the scheme's own, and never from https to
// http.
func snapshotURL(device, given string) (string, error) {
	refuse := func(why string) (string, error) { return "", fmt.Errorf("%w: %s", ErrSnapshotAddress, why) }
	if len(given) > maxSnapshotURL {
		return refuse("a URL too long")
	}
	u, dev, err := onCamera(device, given)
	if err != nil {
		return refuse(err.Error())
	}
	usual := map[string]string{"http": "80", "https": "443"}[u.Scheme]
	switch {
	case usual == "":
		return refuse("neither http nor https")
	case dev.Scheme == "https" && u.Scheme != "https":
		return refuse("http for a camera reached over https")
	}
	port := u.Port()
	if port == "" {
		port = usual
	}
	if port != usual && port != dev.Port() {
		return refuse("port " + port)
	}
	u.Fragment, u.Host = "", net.JoinHostPort(u.Hostname(), port)
	return u.String(), nil
}

// statusError is an HTTP status other than the picture's.
type statusError int

func (e statusError) Error() string { return fmt.Sprintf("onvif: http %d for the snapshot", int(e)) }

func (e statusError) nothingThere() bool {
	return e == http.StatusNotFound || e == http.StatusGone || e == http.StatusMethodNotAllowed || e == http.StatusNotImplemented
}

// get fetches the picture, with the login once the camera asks for one. A
// login that is refused is not sent again.
func (s *Snapshots) get(ctx context.Context) ([]byte, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, s.getIn, ErrSnapshotSlow)
	defer cancel()
	picture, err := s.try(ctx)
	if errors.Is(err, ErrUnauthorized) && s.login != nil {
		if picture, err = s.try(ctx); errors.Is(err, ErrUnauthorized) {
			s.login = nil
		}
	}
	if err != nil && errors.Is(context.Cause(ctx), ErrSnapshotSlow) {
		return nil, ErrSnapshotSlow
	}
	return picture, err
}

// try makes one request. After ErrUnauthorized s.login is what the camera
// asks for, nil when the Hive has none to give.
func (s *Snapshots) try(ctx context.Context) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.url, nil)
	if err != nil {
		return nil, err
	}
	s.authorize(req)
	resp, err := s.soap.send(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusUnauthorized:
		_, _ = io.CopyN(io.Discard, resp.Body, 64<<10) // so that the connection serves the next try
		return nil, s.challenged(resp.Header)
	case resp.StatusCode != http.StatusOK:
		return nil, statusError(resp.StatusCode)
	case resp.ContentLength > MaxSnapshot:
		return nil, ErrSnapshotSize
	}
	picture, err := io.ReadAll(io.LimitReader(resp.Body, MaxSnapshot+1))
	if len(picture) > MaxSnapshot {
		return nil, ErrSnapshotSize
	}
	return picture, err
}

// authorize puts the login of the last answer into a request.
func (s *Snapshots) authorize(req *http.Request) {
	if s.barred() { // since the last picture: the camera may know better now
		s.login = nil
	}
	if s.login != nil {
		req.Header.Set("Authorization", s.login.authorization(s.soap.creds, req.Method, req.URL.RequestURI()))
	}
}

// challenged chooses the login for a camera that answered 401, and is why
// there is no picture yet.
func (s *Snapshots) challenged(h http.Header) error {
	s.login = nil
	if s.soap.creds != (Credentials{}) {
		s.login = chooseLogin(h)
	}
	if s.barred() {
		return ErrSnapshotBasic
	}
	return ErrUnauthorized
}

// barred reports a login that has the password in it as it is, to a camera
// that gets none such.
func (s *Snapshots) barred() bool {
	return s.login != nil && s.login.scheme == "basic" && s.noBasic()
}

// withoutURL takes the URL out of what net/http says.
func withoutURL(err error) error {
	if ue := (*url.Error)(nil); errors.As(err, &ue) {
		return fmt.Errorf("onvif: %w", ue.Err)
	}
	return err
}
