package netscan

import (
	"fmt"
	"net"
	"net/textproto"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The search asks a device for its stream with the Camera's login: a redirect
// must not take it to another host (ADR-0017, decision 9).
func TestCheckRTSPDoesNotFollowARedirect(t *testing.T) {
	for _, status := range []int{301, 302, 303, 305} {
		for name, before := range map[string]string{"at once": "", "after the login": "Digest "} {
			t.Run(fmt.Sprintf("%d %s", status, name), func(t *testing.T) {
				other := listen(t, "127.0.0.2")
				var connected atomic.Int32
				go func() {
					for {
						c, err := other.Accept()
						if err != nil {
							return
						}
						connected.Add(1)
						_ = c.Close()
					}
				}()
				device := listen(t, "127.0.0.1")
				go redirectTo(device, before, fmt.Sprintf("RTSP/1.0 %d Moved\r\nLocation: rtsp://%s/x\r\n\r\n", status, other.Addr()))

				err := CheckRTSP(ctx(t), "rtsp://"+device.Addr().String()+"/main", "admin", "pw")
				if err == nil || !strings.Contains(err.Error(), fmt.Sprint(status)) {
					t.Errorf("err = %v, want the redirect's status %d", err, status)
				}
				time.Sleep(20 * time.Millisecond)
				if n := connected.Load(); n != 0 {
					t.Errorf("the other host got %d connections, want none", n)
				}
			})
		}
	}
}

func listen(t *testing.T, host string) net.Listener {
	t.Helper()
	ln, err := net.Listen("tcp", net.JoinHostPort(host, "0"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	return ln
}

// redirectTo answers one connection: a challenge until a request has a login
// that begins with want, then the redirect.
func redirectTo(ln net.Listener, want, redirect string) {
	c, err := ln.Accept()
	if err != nil {
		return
	}
	defer c.Close()
	r := textproto.NewConn(c)
	for {
		if _, err := r.ReadLine(); err != nil {
			return
		}
		h, _ := r.ReadMIMEHeader()
		answer := redirect
		if !strings.HasPrefix(h.Get("Authorization"), want) {
			answer = "RTSP/1.0 401 Unauthorized\r\nWWW-Authenticate: Digest realm=\"cam\", nonce=\"n1\"\r\n\r\n"
		}
		fmt.Fprint(c, answer)
	}
}
