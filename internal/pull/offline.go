package pull

import (
	"errors"
	"net"
	"os"
	"strings"
	"time"

	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/liberrors"
)

// Reason says why a Stream is not connected (ADR-0015, decision 5). It names
// what the Hive saw; what it cannot name is Unknown, never a guess.
type Reason string

// Reasons.
const (
	Unreachable  Reason = "unreachable"   // no TCP connection to the Camera's address
	LoginRefused Reason = "login_refused" // the camera refuses the Camera's login, or wants one
	// LoginDowngrade: the camera has taken the login with Digest before and now
	// wants it in clear; the Hive does not send it (ADR-0017, decision 10).
	LoginDowngrade Reason = "login_downgrade"
	StreamMissing  Reason = "stream_missing" // the camera has no stream at the path
	Redirect       Reason = "redirect"       // the camera refers to another address, where the Hive does not go
	NoVideo        Reason = "no_video"       // the address took the connection and no video came
	Engine         Reason = "engine"         // the Hive's own engine does not take the stream
	Unknown        Reason = "unknown"        // everything else; the log has the text
)

// Reasons lists every Reason.
func Reasons() []Reason {
	return []Reason{Unreachable, LoginRefused, LoginDowngrade, StreamMissing, Redirect, NoVideo, Engine, Unknown}
}

// Failure is an attempt to connect a Stream that ended without video.
type Failure struct {
	Reason Reason    `json:"reason"`
	At     time.Time `json:"last_attempt"`
}

// Errors of a session whose text alone says enough; nothing of the stream's
// URL is in them.
var (
	errBadURL  = errors.New("pull: the stream's address is not a URL that can be read")
	errNoMedia = errors.New("pull: camera offers no allowed media")
	errSilent  = errors.New("pull: the camera sends no video")
)

// engineError is the Hive's own side of a session: the engine that the Stream
// is published to. It says nothing about the camera.
type engineError struct{ err error }

func (e engineError) Error() string { return "engine: " + e.err.Error() }
func (e engineError) Unwrap() error { return e.err }

// reasonOf names why a session ended. A Stream that had video and lost it is
// Unknown until the next attempt: how a connection broke does not say why.
// The engine is no exception, it hangs up too when a camera stalls.
func reasonOf(err error, hadVideo bool) Reason {
	var engine engineError
	var status liberrors.ErrClientBadStatusCode
	switch {
	case hadVideo:
		return Unknown
	case errors.Is(err, errRedirected):
		return Redirect
	case errors.Is(err, errDowngrade):
		return LoginDowngrade
	case errors.As(err, &engine):
		return Engine
	case errors.As(err, &status):
		return reasonOfStatus(status.Code)
	case silent(err):
		return NoVideo
	case notConnected(err):
		return Unreachable
	}
	return Unknown
}

func reasonOfStatus(code base.StatusCode) Reason {
	switch {
	case code == base.StatusUnauthorized, code == base.StatusForbidden:
		return LoginRefused
	case code == base.StatusNotFound, code == base.StatusGone:
		return StreamMissing
	case redirects(code):
		return Redirect
	}
	return Unknown
}

// silent reports a camera that took the connection and then sent no answer or
// no video in time, or describes a stream without video.
func silent(err error) bool {
	var request liberrors.ErrClientRequestTimedOut
	var tcp liberrors.ErrClientTCPTimeout
	var udp liberrors.ErrClientUDPTimeout
	return errors.Is(err, errNoMedia) || errors.Is(err, errSilent) || errors.As(err, &request) || errors.As(err, &tcp) || errors.As(err, &udp)
}

// notConnected reports a dial that got no connection: a name that does not
// resolve, no answer in time, or connect(2) refused by the address or the
// network. A dial that failed before it (no free file descriptor) is the
// Hive's own trouble.
func notConnected(err error) bool {
	var dial *net.OpError
	if !errors.As(err, &dial) || dial.Op != "dial" {
		return false
	}
	var name *net.DNSError
	var call *os.SyscallError
	return dial.Timeout() || errors.As(dial.Err, &name) || errors.As(dial.Err, &call) && strings.HasPrefix(call.Syscall, "connect")
}
