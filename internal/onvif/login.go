package onvif

import (
	"crypto/md5" //nolint:gosec // HTTP Digest is defined over MD5, and most cameras know nothing else
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"hash"
	"net/http"
	"strings"
)

// digests are the Digest algorithms (RFC 7616) by their names, "" for a
// camera that names none.
var digests = map[string]func() hash.Hash{"": md5.New, "MD5": md5.New, "SHA-256": sha256.New}

// login is how a camera wants the Credentials: HTTP Digest, or Basic.
type login struct {
	challenge
	cnonce string
	count  uint32 // requests with this nonce
}

// challenge is one way to log in that a camera offers.
type challenge struct {
	scheme string // in lower case
	params map[string]string
}

// chooseLogin picks the safest way that the camera offers and we know: Digest
// with SHA-256, Digest with MD5, then Basic, which sends the password in
// clear; nil when there is none.
func chooseLogin(h http.Header) *login {
	var best *login
	rank := 0
	for _, line := range h.Values("WWW-Authenticate") {
		for _, c := range challenges(line) {
			if r := c.rank(); r > rank {
				best, rank = &login{challenge: c, cnonce: rand.Text()}, r
			}
		}
	}
	return best
}

func (c challenge) rank() int {
	algorithm := strings.ToUpper(c.params["algorithm"])
	switch {
	case c.scheme == "basic":
		return 1
	case c.scheme != "digest" || digests[algorithm] == nil || c.params["nonce"] == "" || c.params["qop"] != "" && !c.auth():
		return 0
	case algorithm == "SHA-256":
		return 3
	}
	return 2
}

// auth reports whether the camera takes the protection "auth". One without
// any qop is from before it (RFC 2069).
func (c challenge) auth() bool {
	for _, q := range strings.Split(c.params["qop"], ",") {
		if strings.EqualFold(strings.TrimSpace(q), "auth") {
			return true
		}
	}
	return false
}

// authorization is the header for the next request.
func (l *login) authorization(creds Credentials, method, uri string) string {
	if l.scheme == "basic" {
		return "Basic " + base64.StdEncoding.EncodeToString([]byte(creds.Username+":"+creds.Password))
	}
	l.count++
	p := l.params
	digest := func(parts ...string) string {
		h := digests[strings.ToUpper(p["algorithm"])]()
		_, _ = h.Write([]byte(strings.Join(parts, ":")))
		return hex.EncodeToString(h.Sum(nil))
	}
	secret, request := digest(creds.Username, p["realm"], creds.Password), digest(method, uri)
	out := fmt.Sprintf(`Digest username=%s, realm=%s, nonce=%s, uri=%s`, quoted(creds.Username), quoted(p["realm"]), quoted(p["nonce"]), quoted(uri))
	if l.auth() {
		nc := fmt.Sprintf("%08x", l.count)
		out += fmt.Sprintf(`, response="%s", qop=auth, nc=%s, cnonce="%s"`, digest(secret, p["nonce"], nc, l.cnonce, "auth", request), nc, l.cnonce)
	} else {
		out += fmt.Sprintf(`, response="%s"`, digest(secret, p["nonce"], request))
	}
	if a := p["algorithm"]; a != "" {
		out += ", algorithm=" + a // one of digests, in the camera's spelling
	}
	if o := p["opaque"]; o != "" {
		out += ", opaque=" + quoted(o)
	}
	return out
}

func quoted(s string) string { return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(s) + `"` }

// challenges reads a WWW-Authenticate header, which may offer several: a
// scheme, then name=value pairs with commas between. What it cannot read it
// skips.
func challenges(line string) []challenge {
	var out []challenge
	for line != "" {
		line = strings.TrimLeft(line, " \t,")
		end := strings.IndexAny(line, " \t,=")
		if end < 0 {
			end = len(line)
		}
		word, rest := strings.ToLower(line[:end]), strings.TrimLeft(line[end:], " \t")
		if !strings.HasPrefix(rest, "=") {
			out, line = append(out, challenge{scheme: word, params: map[string]string{}}), rest
			continue
		}
		var v string
		if v, line = value(strings.TrimLeft(rest[1:], " \t")); len(out) > 0 {
			out[len(out)-1].params[word] = v
		}
	}
	return out
}

// value reads a token or a quoted string from the start of s.
func value(s string) (v, rest string) {
	if !strings.HasPrefix(s, `"`) {
		end := strings.IndexAny(s, " \t,")
		if end < 0 {
			end = len(s)
		}
		return s[:end], s[end:]
	}
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		switch s[i] {
		case '"':
			return b.String(), s[i+1:]
		case '\\':
			if i++; i == len(s) {
				return b.String(), ""
			}
		}
		b.WriteByte(s[i])
	}
	return b.String(), ""
}
