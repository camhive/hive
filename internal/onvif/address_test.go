package onvif_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/camhive/hive/internal/camsim"
	"github.com/camhive/hive/internal/onvif"
)

// proxied counts what reaches the proxy that the environment names for every
// test of this package (net/http reads the environment once).
var proxied atomic.Int32

func TestMain(m *testing.M) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		proxied.Add(1)
		http.Error(w, "the proxy saw it", http.StatusBadGateway)
	}))
	for _, name := range []string{"HTTP_PROXY", "HTTPS_PROXY"} {
		_ = os.Setenv(name, proxy.URL)
	}
	_ = os.Unsetenv("NO_PROXY")
	code := m.Run()
	proxy.Close()
	os.Exit(code)
}

// bystander is a host that no camera may send the Hive to: it fails the test
// when it gets any request, with or without a login.
func bystander(t *testing.T) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("another host was asked: %s %s", r.Method, r.URL)
		http.Error(w, "no", http.StatusTeapot)
	}))
	t.Cleanup(s.Close)
	return s
}

// calls are all requests a Client makes, by the service that gets them.
var calls = map[string]struct {
	path string
	do   func(context.Context, *onvif.Client) error
}{
	"device information": {"/onvif/device_service", func(ctx context.Context, c *onvif.Client) error { _, err := c.DeviceInformation(ctx); return err }},
	"services":           {"/onvif/device_service", func(ctx context.Context, c *onvif.Client) error { _, err := c.Capabilities(ctx); return err }},
	"clock":              {"/onvif/device_service", func(ctx context.Context, c *onvif.Client) error { _, err := c.SystemDateAndTime(ctx); return err }},
	"set clock":          {"/onvif/device_service", func(ctx context.Context, c *onvif.Client) error { return c.SetSystemDateAndTime(ctx, time.Now()) }},
	"profiles":           {"/onvif/media_service", func(ctx context.Context, c *onvif.Client) error { _, err := c.Profiles(ctx); return err }},
	"stream": {"/onvif/media_service", func(ctx context.Context, c *onvif.Client) error {
		_, err := c.StreamURI(ctx, "prof_front_main")
		return err
	}},
	"move": {"/onvif/ptz_service", func(ctx context.Context, c *onvif.Client) error {
		return c.ContinuousMove(ctx, "prof_front_main", 1, 0, 0)
	}},
	"stop": {"/onvif/ptz_service", func(ctx context.Context, c *onvif.Client) error { return c.Stop(ctx, "prof_front_main") }},
	"preset": {"/onvif/ptz_service", func(ctx context.Context, c *onvif.Client) error {
		return c.GotoPreset(ctx, "prof_front_main", "preset_1")
	}},
	"presets": {"/onvif/ptz_service", func(ctx context.Context, c *onvif.Client) error {
		_, err := c.Presets(ctx, "prof_front_main")
		return err
	}},
	"events": {"/onvif/events_service", watchMotion},
	"pull":   {"/onvif/subscription/", watchMotion},
}

var errMotion = errors.New("the camera reported motion")

// watchMotion ends with errMotion at the camera's first report.
func watchMotion(ctx context.Context, c *onvif.Client) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	err := c.WatchMotion(ctx, func() {}, func(bool) { cancel(errMotion) })
	if errors.Is(context.Cause(ctx), errMotion) {
		return nil
	}
	return err
}

// strayCamera is a camera with a login; mutate makes it misbehave.
func strayCamera(t *testing.T, mutate func(*camsim.Config)) *httptest.Server {
	t.Helper()
	srv, _ := mockCamera(t, func(c *camsim.Config) {
		c.Username, c.Password = "admin", "secret"
		c.Cameras = []camsim.Camera{{Name: "front", Motion: 3 * time.Second}}
		mutate(c)
	})
	return srv
}

// inFront serves cam with first in front of it, which reports whether it
// answered the request itself.
func inFront(t *testing.T, cam *httptest.Server, first func(w http.ResponseWriter, body string) bool) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if !first(w, string(body)) {
			r.Body = io.NopCloser(bytes.NewReader(body))
			cam.Config.Handler.ServeHTTP(w, r)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

func clientOf(address string, opts ...onvif.Option) *onvif.Client {
	return onvif.NewClient(address+"/onvif/device_service", onvif.Credentials{Username: "admin", Password: "secret"}, opts...)
}

// ADR-0017, decision 8: a redirect fails the call, and the host it names
// gets no request at all.
func TestNoCallFollowsARedirect(t *testing.T) {
	for name, call := range calls {
		for _, status := range []int{300, 301, 302, 303, 304, 307, 308} {
			t.Run(name+" "+strconv.Itoa(status), func(t *testing.T) {
				other := bystander(t)
				cam := strayCamera(t, func(c *camsim.Config) {
					c.Redirect = camsim.Redirect{Path: call.path, To: other.URL + call.path, Status: status}
				})
				err := call.do(ctx(t), clientOf(cam.URL))
				if !errors.Is(err, onvif.ErrRedirect) || strings.Contains(err.Error(), other.URL) {
					t.Errorf("%v, want ErrRedirect without the address", err)
				}
			})
		}
	}
}

// A camera that gives another host and port for every service, subscription
// and stream is asked at its own address all the same, and works: also one
// that tells its services in one of the two answers only.
func TestTheHostOfAServiceIsNotTheCamerasWord(t *testing.T) {
	const old = "without GetServices"
	for _, profile := range []camsim.Profile{camsim.Normal, camsim.Quirky, old} {
		for name, call := range calls {
			t.Run(string(profile)+" "+name, func(t *testing.T) {
				t.Parallel()
				at, _ := url.Parse(bystander(t).URL)
				cam := strayCamera(t, func(c *camsim.Config) {
					c.Host = at.Hostname()
					c.ONVIFPort, _ = strconv.Atoi(at.Port())
					if profile != old {
						c.Profile = profile
					}
				})
				if profile == old {
					cam = inFront(t, cam, func(w http.ResponseWriter, body string) bool {
						if !strings.Contains(body, "GetServices") {
							return false
						}
						http.Error(w, "unknown", http.StatusBadRequest)
						return true
					})
				}
				if err := call.do(ctx(t), clientOf(cam.URL)); err != nil {
					t.Error(err)
				}
			})
		}
	}
}

func TestAStreamIsOnTheCamerasHost(t *testing.T) {
	cam := strayCamera(t, func(c *camsim.Config) { c.Host, c.RTSPPort, c.Profile = "cloud.example", 7447, camsim.Quirky })
	got, err := clientOf(cam.URL).StreamURI(ctx(t), "prof_front_sub")
	if want := "rtsp://127.0.0.1:7447/front/sub?profile=prof_front_sub"; err != nil || got != want {
		t.Errorf("%q, %v, want %q", got, err, want)
	}
}

// A camera reached by name or over IPv6 stays there.
func TestACameraByNameAndOverIPv6(t *testing.T) {
	for host, listen := range map[string]string{"localhost": "localhost:0", "[::1]": "[::1]:0"} {
		t.Run(host, func(t *testing.T) {
			ln, err := new(net.ListenConfig).Listen(t.Context(), "tcp", listen)
			if err != nil {
				t.Skip(err)
			}
			at, _ := url.Parse(bystander(t).URL)
			port, _ := strconv.Atoi(at.Port())
			h, _ := camsim.ONVIFHandler(camsim.Config{Host: at.Hostname(), ONVIFPort: port, RTSPPort: port, Username: "admin", Password: "secret",
				Cameras: []camsim.Camera{{Name: "front", Motion: 3 * time.Second}}})
			cam := &httptest.Server{Listener: ln, Config: &http.Server{Handler: h, ReadHeaderTimeout: time.Second}}
			cam.Start()
			defer cam.Close()
			_, own, _ := net.SplitHostPort(ln.Addr().String())
			c := clientOf("http://" + host + ":" + own)
			for name, call := range calls {
				if err := call.do(ctx(t), c); err != nil {
					t.Errorf("%s: %v", name, err)
				}
			}
			if got, err := c.StreamURI(ctx(t), "prof_front_main"); err != nil || got != "rtsp://"+host+":"+at.Port()+"/front/main" {
				t.Errorf("stream %q, %v", got, err)
			}
		})
	}
}

// The environment names a proxy (TestMain). net/http never uses one for
// loopback, so this camera has a name, which leads to it at the dial.
func TestNoProxyIsUsed(t *testing.T) {
	cam := strayCamera(t, func(*camsim.Config) {})
	at, _ := url.Parse(cam.URL)
	dial := func(ctx context.Context, network, address string) (net.Conn, error) {
		if strings.HasPrefix(address, "cam.example:") {
			address = at.Host
		}
		return new(net.Dialer).DialContext(ctx, network, address)
	}
	for name, call := range calls {
		if err := call.do(ctx(t), clientOf("http://cam.example", onvif.WithHTTPClient(onvif.HTTPClientVia(dial)))); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	short, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	_, _ = clientOf("https://cam.example", onvif.WithHTTPClient(onvif.HTTPClientVia(dial))).DeviceInformation(short) // speaks no TLS; HTTPS_PROXY must not see it either
	if n := proxied.Load(); n != 0 {
		t.Errorf("the proxy got %d requests", n)
	}
}

// A camera that takes the connection and then says nothing, or stops in the
// middle, ends every call: the context of the motion watcher lives as long as
// the Hive, so nothing else would free it.
func TestASilentCameraEndsTheCall(t *testing.T) {
	for how, says := range map[string]string{
		"silent":              "",
		"stops in the middle": "HTTP/1.1 200 OK\r\nContent-Length: 1000\r\n\r\n<s:Envelope",
	} {
		for name, call := range calls {
			t.Run(how+" "+name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					dial := func(context.Context, string, string) (net.Conn, error) {
						hive, cam := net.Pipe()
						go func() {
							defer func() { _ = cam.Close() }()
							r := bufio.NewReader(cam)
							if req, err := http.ReadRequest(r); err == nil {
								_, _ = io.Copy(io.Discard, req.Body)
								_, _ = io.WriteString(cam, says)
							}
							_, _ = io.Copy(io.Discard, r) // until the Hive hangs up
						}()
						return hive, nil
					}
					long, cancel := context.WithTimeout(t.Context(), time.Hour)
					defer cancel()
					began := time.Now()
					err := call.do(long, clientOf("http://cam.example", onvif.WithHTTPClient(onvif.HTTPClientVia(dial))))
					if d := time.Since(began); err == nil || d > 20*time.Second { // the services are asked for in two ways
						t.Errorf("%v after %v", err, d)
					}
				})
			})
		}
	}
}

func TestTheHeadersOfAnAnswerAreBounded(t *testing.T) {
	for size, fits := range map[int]bool{32 << 10: true, 128 << 10: false} {
		cam := inFront(t, strayCamera(t, func(*camsim.Config) {}), func(w http.ResponseWriter, _ string) bool {
			w.Header().Set("X-Padding", strings.Repeat("a", size))
			return false
		})
		if _, err := clientOf(cam.URL).DeviceInformation(ctx(t)); (err == nil) != fits {
			t.Errorf("%d bytes of headers: %v", size, err)
		}
	}
}

// An answer to discovery may say where on the sender the service is, not that
// it is on another host.
func TestADiscoveredDeviceIsWhereItAnsweredFrom(t *testing.T) {
	answer := func(xaddrs string) []onvif.Discovered {
		t.Helper()
		conn, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		go func() {
			buf := make([]byte, 64<<10)
			n, from, err := conn.ReadFromUDP(buf)
			if err != nil {
				return
			}
			_, id, _ := strings.Cut(string(buf[:n]), "<w:MessageID>")
			id, _, _ = strings.Cut(id, "<")
			_, _ = conn.WriteToUDP([]byte(`<Envelope><Header><RelatesTo>`+id+`</RelatesTo></Header><Body><ProbeMatches><ProbeMatch><EndpointReference><Address>urn:uuid:1</Address></EndpointReference><XAddrs>`+
				xaddrs+`</XAddrs></ProbeMatch></ProbeMatches></Body></Envelope>`), from)
		}()
		found, err := onvif.Discover(ctx(t), onvif.DiscoverOptions{Timeout: 200 * time.Millisecond, Address: conn.LocalAddr().String()})
		if err != nil {
			t.Fatal(err)
		}
		return found
	}
	for xaddrs, want := range map[string]string{
		"http://127.0.0.1:8000/onvif/device_service":                                           "http://127.0.0.1:8000/onvif/device_service",
		"http://cloud.example:8000/onvif/device_service?a=b":                                   "http://127.0.0.1:8000/onvif/device_service?a=b",
		"https://cloud.example/onvif":                                                          "https://127.0.0.1/onvif",
		"http://[fe80::1]/onvif http://10.0.0.5/onvif http://127.0.0.1/v2 http://127.0.0.1/v3": "http://127.0.0.1/v2",
		"http://admin:secret@127.0.0.1/onvif":                                                  "http://127.0.0.1/onvif",
		"soap.udp://127.0.0.1:3702/ http://10.0.0.5/onvif":                                     "http://127.0.0.1/onvif",
		"http://10.0.0.5/first http://10.0.0.6/second":                                         "http://127.0.0.1/first",
		"http://%zz/ nonsense":                                                                 "",
		"":                                                                                     "",
	} {
		got := ""
		if found := answer(xaddrs); len(found) == 1 {
			got = found[0].XAddr
		}
		if got != want {
			t.Errorf("announced %q: got %q, want %q", xaddrs, got, want)
		}
	}
}
