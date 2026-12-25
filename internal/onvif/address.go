package onvif

import (
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Where requests go is not the camera's word (ADR-0017, decision 8): they
// carry the Camera's login. This file is the only place that makes an HTTP
// client, sends a request or reads an address that a camera gave.

// ErrRedirect is a camera that answered with a redirect. It is not followed:
// the host it names has seen no request.
var ErrRedirect = errors.New("onvif: the camera answered with a redirect, which is not followed")

// ErrStreamAddress is a profile whose stream address is of no use: none, no
// URL, or neither rtsp nor rtsps.
var ErrStreamAddress = errors.New("onvif: no usable stream address")

const (
	connectIn = 5 * time.Second
	answerIn  = 10 * time.Second // the last byte included; more than a long-poll for events takes
)

func newHTTPClient() *http.Client {
	return &http.Client{
		Timeout: answerIn,
		Transport: &http.Transport{ // no Proxy
			DialContext:         (&net.Dialer{Timeout: connectIn}).DialContext,
			TLSHandshakeTimeout: connectIn, IdleConnTimeout: 10 * time.Second, MaxIdleConnsPerHost: 1,
			MaxResponseHeaderBytes: 64 << 10, DisableCompression: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// send makes one request; any redirect is ErrRedirect.
func (c *Client) send(req *http.Request) (*http.Response, error) {
	resp, err := c.http.Do(req)
	if err == nil && resp.StatusCode >= 300 && resp.StatusCode < 400 {
		_ = resp.Body.Close()
		return nil, ErrRedirect
	}
	return resp, err
}

// onCamera reads a URL that a camera gave and puts it on the host of its
// device service address, which it returns too. Scheme, port, path and query
// are the camera's word; a login in the URL is dropped. No error has the URL
// in it, as some cameras put the login in the query.
func onCamera(device, given string) (u, dev *url.URL, err error) {
	dev, err = url.Parse(device)
	if err != nil || dev.Hostname() == "" {
		return nil, nil, errors.New("the camera has no address")
	}
	u, err = url.Parse(given)
	if err != nil || u.Opaque != "" {
		return nil, nil, errors.New("not a URL")
	}
	u.User, u.Host = nil, strings.TrimSuffix(net.JoinHostPort(dev.Hostname(), u.Port()), ":")
	return u, dev, nil
}

// serviceURL is where a service is that the camera announced at given: on the
// scheme, host and port of the device service. "" is no service.
func serviceURL(device, given string) string {
	given = strings.TrimSpace(given)
	u, dev, err := onCamera(device, given)
	if given == "" || err != nil {
		return ""
	}
	u.Scheme, u.Host = dev.Scheme, dev.Host
	return u.String()
}

// streamURL is where a stream is whose URI the camera gave: on the camera, on
// the port it said, as RTSP is never on the ONVIF one. Only rtsp and rtsps are
// streams.
func streamURL(device, given string) (string, error) {
	given = strings.TrimSpace(given)
	if given == "" {
		return "", fmt.Errorf("%w: it is empty", ErrStreamAddress)
	}
	u, _, err := onCamera(device, given)
	if err != nil {
		return "", fmt.Errorf("%w: %w", ErrStreamAddress, err)
	}
	if u.Scheme != "rtsp" && u.Scheme != "rtsps" {
		return "", fmt.Errorf("%w: neither rtsp nor rtsps", ErrStreamAddress)
	}
	return u.String(), nil
}

// deviceAt picks the device service address among those that the device at
// host announced: the first one on that host, else the first one, put there;
// "" when none is http or https.
func deviceAt(host string, announced []string) string {
	sender := (&url.URL{Scheme: "http", Host: net.JoinHostPort(host, "")}).String() // brackets and zone of IPv6
	first := ""
	for _, given := range announced {
		u, _, err := onCamera(sender, given)
		if err != nil || u.Scheme != "http" && u.Scheme != "https" {
			continue
		}
		if was, _ := url.Parse(given); was.Hostname() == host {
			return u.String()
		}
		if first == "" {
			first = u.String()
		}
	}
	return first
}
