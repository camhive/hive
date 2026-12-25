package onvif

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// ADR-0025, decision 2: the URL is built on the Camera's own address, so
// whatever the camera answers, the request and the login go there.
func TestTheSnapshotURLIsTheCamerasOwn(t *testing.T) {
	const cam, tls = "http://10.0.0.5:8000/onvif/device_service", "https://cam.lan/onvif/device_service"
	for _, c := range []struct{ device, given, want string }{
		{cam, "http://10.0.0.5:8000/snap.jpg?ch=1&q=2", "http://10.0.0.5:8000/snap.jpg?ch=1&q=2"},
		{cam, "http://10.0.0.5/a%2Fb/snap", "http://10.0.0.5:80/a%2Fb/snap"},
		{cam, "http://192.168.1.10/snap?u=a", "http://10.0.0.5:80/snap?u=a"},
		{cam, "http://192.168.1.10:8000/snap", "http://10.0.0.5:8000/snap"},
		{cam, "http://cloud.example/snap", "http://10.0.0.5:80/snap"},
		{cam, "http://admin:secret@10.0.0.5/snap#x", "http://10.0.0.5:80/snap"},
		{cam, "http://10.0.0.5//elsewhere.example/snap", "http://10.0.0.5:80//elsewhere.example/snap"},
		{cam, "HTTPS://10.0.0.5/snap", "https://10.0.0.5:443/snap"},
		{cam, "http://10.0.0.5:9997/v3/paths/list", ""},
		{cam, "http://10.0.0.5:443/snap", ""},
		{cam, "ftp://10.0.0.5/snap", ""},
		{cam, "file:///etc/passwd", ""},
		{cam, "http:snap", ""},
		{cam, "/snap.jpg", ""},
		{cam, "http://10.0.0.5/a\nb", ""},
		{cam, "http://10.0.0.5/" + strings.Repeat("a", 2048-16), "http://10.0.0.5:80/" + strings.Repeat("a", 2048-16)},
		{cam, "http://10.0.0.5/" + strings.Repeat("a", 2048-15), ""},
		{"http://10.0.0.5/onvif", "http://10.0.0.5:80/snap", "http://10.0.0.5:80/snap"},
		{"http://[fe80::1%25eth0]:8000/onvif", "http://10.0.0.5/snap", "http://[fe80::1%25eth0]:80/snap"},
		{tls, "https://cam.lan/snap", "https://cam.lan:443/snap"},
		{tls, "http://cam.lan/snap", ""},
		{tls, "http://cam.lan:443/snap", ""},
	} {
		got, err := snapshotURL(c.device, c.given)
		if got != c.want || (err == nil) != (c.want != "") {
			t.Errorf("%.60s of %s:\n %.80q, %v\nwant %.80q", c.given, c.device, got, err, c.want)
		}
		if err != nil && strings.Contains(err.Error(), "?") {
			t.Errorf("the refusal tells the query: %v", err)
		}
	}
}

// mayBasic is the answer for a camera that has never done Digest: it is not
// barred from Basic.
func mayBasic() bool { return false }

// The examples of RFC 7616 (3.9.1) and RFC 2617's form without qop, as old
// cameras ask for it.
func TestDigestAsTheRFCsHaveIt(t *testing.T) {
	const asked = `realm="http-auth@example.org", nonce="7ypf/xlj9XXwfDPEoM4URrv/xwf94BcCAzFZH4GiTo0v", opaque="FQhe/qaU925kfnzjCev0ciny7QMkPqMAFRtzCUYo5tdS"`
	for name, c := range map[string]struct {
		headers []string
		want    []string
	}{
		"MD5":                   {[]string{`Digest qop="auth, auth-int", algorithm=MD5, ` + asked}, []string{`response="8ca523f5e9506fed4657c9700eebdbec"`, "algorithm=MD5", "qop=auth", "nc=00000001", `opaque="FQhe`, `username="Mufasa"`, `uri="/dir/index.html"`}},
		"SHA-256":               {[]string{`Digest qop="auth", algorithm=SHA-256, ` + asked}, []string{`response="753927fa0e85d155564e2e272a28d1802ca10daf4496794697cf8db5856cb6c1"`, "algorithm=SHA-256"}},
		"the better":            {[]string{`Basic realm="x"`, `Digest qop="auth", algorithm=MD5, ` + asked, `Digest qop="auth", algorithm=SHA-256, ` + asked}, []string{`response="7539`}},
		"all in one":            {[]string{`Basic realm="a, b", Digest qop="auth", algorithm=SHA-256, ` + asked + `, Digest qop="auth", ` + asked}, []string{`response="7539`}},
		"unknown, then a known": {[]string{`Digest algorithm=SHA-512-256, qop="auth", ` + asked + `, Negotiate`, `Basic realm="x"`}, []string{"Basic TXVmYXNhOkNpcmNsZSBvZiBMaWZl"}},
		"only auth-int":         {[]string{`Digest qop="auth-int", ` + asked}, nil},
		"nothing we speak":      {[]string{`Negotiate`, `Bearer realm="x"`, `"`, `=`, `Digest`, ``}, nil},
	} {
		t.Run(name, func(t *testing.T) {
			l := chooseLogin(headers(c.headers))
			if l == nil || c.want == nil {
				if l != nil || c.want != nil {
					t.Fatalf("login %+v", l)
				}
				return
			}
			l.cnonce = "f2/wE4q74E6zIJEtWaHKaf5wv/H5QzzpXusqGemxURZJ"
			got := l.authorization(Credentials{"Mufasa", "Circle of Life"}, http.MethodGet, "/dir/index.html")
			for _, w := range c.want {
				if !strings.Contains(got, w) {
					t.Errorf("no %s in %s", w, got)
				}
			}
		})
	}
	old := chooseLogin(headers([]string{`Digest realm="testrealm@host.com", nonce="dcd98b7102dd2f0e8b11d0f600bfb0c093"`}))
	if got := old.authorization(Credentials{"Mufasa", "Circle Of Life"}, http.MethodGet, "/dir/index.html"); !strings.Contains(got, `response="670fd8c2df070c60b045671b8b24ff02"`) || strings.Contains(got, "qop") {
		t.Errorf("without qop: %s", got)
	}
	tricky := chooseLogin(headers([]string{`Digest realm="a \"b\\", nonce="n", qop=auth`}))
	first, second := tricky.authorization(Credentials{`us"er`, "p"}, "GET", "/"), tricky.authorization(Credentials{`us"er`, "p"}, "GET", "/")
	if !strings.Contains(first, `realm="a \"b\\"`) || !strings.Contains(first, `username="us\"er"`) || !strings.Contains(second, "nc=00000002") {
		t.Errorf("quotes and the count:\n%s\n%s", first, second)
	}
}

func headers(challenges []string) http.Header { return http.Header{"Www-Authenticate": challenges} }

// Every address a camera gives, at a camera on a port of its own.
func TestAnAddressACameraGives(t *testing.T) {
	const cam = "http://10.0.0.5:8000/onvif/device_service"
	for _, c := range []struct{ device, given, service, stream string }{
		{cam, "http://10.0.0.5:8000/onvif/media?a=b", "http://10.0.0.5:8000/onvif/media?a=b", ""},
		{cam, "rtsp://10.0.0.5:554/user=a_password=b_channel=1.sdp?real_stream#x", "http://10.0.0.5:8000/user=a_password=b_channel=1.sdp?real_stream#x", "rtsp://10.0.0.5:554/user=a_password=b_channel=1.sdp?real_stream#x"},
		{cam, "rtsps://cloud.example/s", "http://10.0.0.5:8000/s", "rtsps://10.0.0.5/s"},
		{cam, " rtsp://admin:secret@cloud.example:7447/a%2Fb ", "http://10.0.0.5:8000/a%2Fb", "rtsp://10.0.0.5:7447/a%2Fb"},
		{cam, "rtsp:///s", "http://10.0.0.5:8000/s", "rtsp://10.0.0.5/s"},
		{cam, "RTSP://cloud.example/s", "http://10.0.0.5:8000/s", "rtsp://10.0.0.5/s"},
		{cam, "rtmp://10.0.0.5/s", "http://10.0.0.5:8000/s", ""},
		{cam, "/onvif/media", "http://10.0.0.5:8000/onvif/media", ""},
		{cam, "//cloud.example/m", "http://10.0.0.5:8000/m", ""},
		{cam, "http://10.0.0.5//cloud.example/m", "http://10.0.0.5:8000//cloud.example/m", ""},
		{"https://cam.lan/onvif", "http://cloud.example:81/m", "https://cam.lan/m", ""},
		{"http://[fe80::1%25eth0]:8000/onvif", "rtsp://[2001:db8::1]:554/s", "http://[fe80::1%25eth0]:8000/s", "rtsp://[fe80::1%25eth0]:554/s"},
		{"http://[fd00::5]/onvif", "rtsp://10.0.0.5/s", "http://[fd00::5]/s", "rtsp://[fd00::5]/s"},
		{cam, "http:cloud.example/m", "", ""},
		{cam, "http://cloud.example/%zz?password=secret", "", ""},
		{cam, "  ", "", ""},
		{"http://%zz/", "http://cloud.example/m", "", ""},
		{"", "http://cloud.example/m", "", ""},
	} {
		if got := serviceURL(c.device, c.given); got != c.service {
			t.Errorf("service %q of %q:\n %q\nwant %q", c.given, c.device, got, c.service)
		}
		if got, err := streamURL(c.device, c.given); got != c.stream || (err == nil) != (c.stream != "") || err != nil && !errors.Is(err, ErrStreamAddress) || err != nil && strings.Contains(err.Error(), "secret") {
			t.Errorf("stream %q of %q:\n %q, %v\nwant %q", c.given, c.device, got, err, c.stream)
		}
	}
}

// Discovery is IPv4 today; a sender with an IPv6 address has a URL all the same.
func TestADeviceOverIPv6(t *testing.T) {
	for _, c := range []struct{ host, given, want string }{
		{"fd00::5", "http://10.0.0.5:8000/onvif", "http://[fd00::5]:8000/onvif"},
		{"fd00::5", "http://10.0.0.5/first http://[fd00::5]/own", "http://[fd00::5]/own"},
		{"fe80::1%eth0", "https://cloud.example/onvif", "https://[fe80::1%25eth0]/onvif"},
	} {
		if got := deviceAt(c.host, strings.Fields(c.given)); got != c.want {
			t.Errorf("%s at %s:\n %q\nwant %q", c.given, c.host, got, c.want)
		}
	}
}

// The login must not go through a proxy that the environment names.
func TestNoProxyForSnapshots(t *testing.T) {
	if tr := NewSnapshots("http://10.0.0.5/", Credentials{}, "p", mayBasic).soap.http.Transport.(*http.Transport); tr.Proxy != nil {
		t.Error("snapshots go through a proxy")
	}
}

// A device service that redirects would take the login elsewhere too.
func TestTheQuestionForTheURLIsNotRedirected(t *testing.T) {
	reached := false
	other := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true }))
	defer other.Close()
	cam := httptest.NewServer(http.RedirectHandler(other.URL, http.StatusTemporaryRedirect))
	defer cam.Close()
	if _, err := NewSnapshots(cam.URL+"/onvif/device_service", Credentials{"admin", "secret"}, "p", mayBasic).Fetch(t.Context()); !errors.Is(err, ErrRedirect) || reached {
		t.Errorf("%v, the other host was reached: %v", err, reached)
	}
}
