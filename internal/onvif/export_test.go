package onvif

import (
	"context"
	"net"
	"net/http"
	"time"
)

// Within makes a picture's time limit shorter.
func (s *Snapshots) Within(d time.Duration) *Snapshots { s.getIn = d; return s }

// WithHTTPClient replaces the HTTP client.
func WithHTTPClient(h *http.Client) Option { return func(c *Client) { c.http = h } }

// HTTPClientVia is the HTTP client every Client has, with connections made by dial.
func HTTPClientVia(dial func(ctx context.Context, network, address string) (net.Conn, error)) *http.Client {
	h := newHTTPClient()
	h.Transport.(*http.Transport).DialContext = dial
	return h
}
