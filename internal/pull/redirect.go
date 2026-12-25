package pull

import (
	"context"
	"errors"
	"fmt"
	"net"
	"strings"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
)

// Where the RTSP client goes is not the camera's word (ADR-0017, decision 9):
// it carries the Camera's login. The library follows redirects to any host and
// has no option against it, so a session gives it two guards, and each is
// enough alone against another host: answer and dial.

// maxRedirects is how often a session goes where the camera refers it to,
// within the Camera's host.
const maxRedirects = 5

// maxDials is how many connections a session gets, whatever answer lets
// through: the first, the redirects, and the changes from UDP to TCP.
const maxDials = 10

var errRedirected = errors.New("pull: the camera refers to where the hive does not follow: another host, or too often")

// cameraHost is the host that one session with a camera stays on. Only the
// client's own goroutine uses it.
type cameraHost struct {
	scheme    string // of the present connection: one with TLS is not left for one without
	name      string // as the stream's address has it
	ip        string // that the session is connected to; "" before
	redirects int    // followed so far
	dials     int    // so far

	connect func(ctx context.Context, network, addr string) (net.Conn, error)
}

func newCameraHost(src *base.URL) *cameraHost {
	return &cameraHost{scheme: src.Scheme, name: src.Hostname(), connect: (&net.Dialer{}).DialContext}
}

// guard puts both guards into a client that has not started.
func (h *cameraHost) guard(c *gortsplib.Client) {
	c.OnResponse = h.answer
	c.DialContext = h.dial
}

func (h *cameraHost) is(host string) bool {
	return strings.EqualFold(host, h.name) || host == h.ip && h.ip != ""
}

// answer reads every answer before the library acts on it. A place to go stays
// in it only if the Hive built it itself on the Camera's host; without one the
// library ends the session with the camera's status.
func (h *cameraHost) answer(res *base.Response) {
	given := res.Header["Location"]
	delete(res.Header, "Location")
	if !redirects(res.StatusCode) || len(given) != 1 || h.redirects == maxRedirects {
		return
	}
	if u := h.within(given[0]); u != nil {
		h.redirects++
		h.scheme = u.Scheme
		res.Header["Location"] = base.HeaderValue{u.String()}
	}
}

func redirects(code base.StatusCode) bool { return code >= 300 && code < 400 }

// within reads the address that a camera refers to. It is nil when that is not
// on the Camera's host, is no RTSP or gives up TLS. A login in it is dropped.
func (h *cameraHost) within(given string) *base.URL {
	u, err := base.ParseURL(given)
	if err != nil || !h.is(u.Hostname()) || h.scheme == "rtsps" && u.Scheme != h.scheme {
		return nil
	}
	return u.CloneWithoutCredentials()
}

// dial makes every connection of the client, whatever led it there. It looks
// the Camera's name up once: a changed DNS answer does not move a session.
func (h *cameraHost) dial(ctx context.Context, network, addr string) (net.Conn, error) {
	host, port, err := net.SplitHostPort(addr)
	if err != nil || !h.is(host) || h.dials == maxDials {
		return nil, errRedirected
	}
	h.dials++
	if h.ip != "" {
		addr = net.JoinHostPort(h.ip, port)
	}
	c, err := h.connect(ctx, network, addr)
	if err != nil && h.redirects > 0 { // not wrapped: the Camera's own address did answer
		return nil, fmt.Errorf("pull: where the camera refers to on its own host: %v", err) //nolint:errorlint // see above
	}
	if err != nil {
		return nil, err
	}
	h.ip, _, _ = net.SplitHostPort(c.RemoteAddr().String())
	return c, nil
}
