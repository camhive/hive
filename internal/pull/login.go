package pull

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"sync/atomic"

	"github.com/bluenviron/gortsplib/v5"
	"github.com/bluenviron/gortsplib/v5/pkg/base"
	"github.com/bluenviron/gortsplib/v5/pkg/headers"
	"github.com/bluenviron/gortsplib/v5/pkg/liberrors"
)

// How the login goes to the camera is not the camera's word alone (ADR-0017,
// decision 10): one that has taken it with Digest does not get it in clear
// (Basic) any more. The library answers whatever is offered, so a session
// gives it two guards, and each is enough alone: answer and request.

// Login is what is remembered of how a camera takes the Camera's login.
type Login struct {
	Digest   bool   // it has taken it with Digest
	Remember func() // that it did just now; nil: nobody remembers
}

var errDowngrade = errors.New("pull: the camera asks for the password in clear (Basic) and has taken the login with Digest before: not sent")

// login is how the login goes to the camera in one session. Only the client's
// own goroutine uses it, but for cause.
type login struct {
	client   *gortsplib.Client
	remember func()
	tell     func(inClear bool)

	refusal error  // why Basic is not sent; nil: it is, when nothing else is offered
	scheme  string // of the login in the last request, in lower case; "" without one
	asked   bool   // the last request was for the stream's description

	refused atomic.Bool // the camera's last challenge was Basic alone, and refusal is why there was no answer
}

func newLogin(c *gortsplib.Client, cfg Config) *login {
	l := &login{client: c, tell: cfg.OnLogin}
	known, err := cfg.Login()
	switch {
	case err != nil:
		l.refusal = fmt.Errorf("pull: it cannot be read how the camera took the login before, so none is sent in clear: %w", err)
	case known.Digest:
		l.refusal = errDowngrade
	}
	l.remember = known.Remember
	return l
}

// guard puts both guards into a client that has not started, before what it
// already does with an answer.
func (l *login) guard() {
	then := l.client.OnResponse
	l.client.OnRequest = l.request
	l.client.OnResponse = func(res *base.Response) {
		l.answer(res)
		then(res)
	}
}

// request sees every request as it is sent.
func (l *login) request(req *base.Request) {
	l.scheme, l.asked = "", req.Method == base.Describe
	if a := req.Header["Authorization"]; len(a) > 0 {
		scheme, _, _ := strings.Cut(a[0], " ")
		l.scheme = strings.ToLower(scheme)
	}
	if l.scheme == "basic" && l.refusal != nil {
		delete(req.Header, "Authorization")
		l.scheme = ""
		l.refused.Store(true)
	}
}

// answer reads every answer before the library acts on it.
func (l *login) answer(res *base.Response) {
	if res.StatusCode == base.StatusUnauthorized {
		l.challenged(res)
	}
	if res.StatusCode == base.StatusOK {
		l.accepted()
	}
}

// challenged leaves of a camera's offers what the library may answer: Digest
// if there is one that it can, else all of them, or none that is in clear.
func (l *login) challenged(res *base.Response) {
	offers := res.Header["WWW-Authenticate"]
	digest := digestOffers(offers)
	l.refused.Store(len(digest) == 0 && l.refusal != nil && offersBasic(offers))
	if len(digest) > 0 || l.refusal != nil {
		res.Header["WWW-Authenticate"] = digest
	}
}

// accepted notes what the camera took: a 200 to a request with the login, or
// to the question for the stream without one.
func (l *login) accepted() {
	if l.scheme == "" && !l.asked {
		return // OPTIONS, say: the camera may still ask for the login
	}
	l.tell(l.scheme == "basic" && l.client.Scheme != "rtsps")
	if l.scheme == "digest" && l.refusal == nil {
		l.refusal = errDowngrade
		if l.remember != nil {
			l.remember()
		}
	}
}

var (
	digestOffer = regexp.MustCompile(`(?i)(?:^|,)\s*digest\s+(.*)`)
	basicOffer  = regexp.MustCompile(`(?i)(?:^|,)\s*basic(?:\s|$)`)
)

// digestOffers are those that the library can answer, each in a line of its
// own, as it reads one offer from a line, and in the letters it knows.
func digestOffers(offers base.HeaderValue) (digest base.HeaderValue) {
	for _, line := range offers {
		m := digestOffer.FindStringSubmatch(line)
		if m == nil {
			continue
		}
		offer := base.HeaderValue{"Digest " + m[1]}
		if new(headers.Authenticate).Unmarshal(offer) == nil {
			digest = append(digest, offer...)
		}
	}
	return digest
}

func offersBasic(offers base.HeaderValue) bool {
	for _, line := range offers {
		if basicOffer.MatchString(line) {
			return true
		}
	}
	return false
}

// cause is why a session ended: the refusal, when the library had no login
// left to give for it.
func (l *login) cause(err error) error {
	var none liberrors.ErrClientAuthSetup
	var status liberrors.ErrClientBadStatusCode
	if l.refused.Load() && (errors.As(err, &none) || errors.As(err, &status) && status.Code == base.StatusUnauthorized) {
		return l.refusal
	}
	return err
}
