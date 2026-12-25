package camsim

import (
	"bytes"
	"crypto/md5" //nolint:gosec // HTTP Digest is defined over MD5 (RFC 7616), and most cameras know nothing else
	"crypto/subtle"
	"encoding/hex"
	"fmt"
	"image"
	"image/jpeg"
	"net/http"
	"regexp"
)

// snapshotPath is where the simulator serves the current pictures.
const snapshotPath = "/onvif/snapshot/"

// snapshotURI is what GetSnapshotUri returns.
func (c *Config) snapshotURI(cam Camera, s Stream) string {
	if c.SnapshotURI != "" {
		return c.SnapshotURI
	}
	return fmt.Sprintf("http://%s:%d%s%s?channel=1&quality=high", c.Host, c.ONVIFPort, snapshotPath, profileToken(cam, s))
}

// serveSnapshot answers with the Camera's current main picture, as most
// cameras do whatever the profile. With a login it wants HTTP Digest.
func (c *Config) serveSnapshot(w http.ResponseWriter, r *http.Request) {
	cam, _, ok := lookupProfile(c, r.PathValue("profile"))
	if !ok || !cam.Snapshot {
		http.NotFound(w, r)
		return
	}
	if c.Username != "" && !digestOK(r, c.Username, c.Password) {
		w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Digest realm="camsim", qop="auth", nonce=%q`, digestNonce))
		http.Error(w, "login", http.StatusUnauthorized)
		return
	}
	pictures := c.pictures
	if pictures == nil { // no streams run
		pictures = plainPicture
	}
	picture, err := pictures(cam)
	if err != nil {
		http.Error(w, "no picture yet", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	_, _ = w.Write(picture)
}

// plainPicture is a grey picture of the main stream's size.
func plainPicture(cam Camera) ([]byte, error) {
	var b bytes.Buffer
	err := jpeg.Encode(&b, image.NewGray(image.Rect(0, 0, cam.Main.Width, cam.Main.Height)), nil)
	return b.Bytes(), err
}

// digestNonce never changes: replay protection is no concern of a simulator.
const digestNonce = "c2ltdWxhdGVk"

var digestField = regexp.MustCompile(`(\w+)="?([^",]*)"?`)

// digestOK checks an RFC 7616 Authorization with MD5 and qop=auth.
func digestOK(r *http.Request, user, pass string) bool {
	f := map[string]string{}
	for _, m := range digestField.FindAllStringSubmatch(r.Header.Get("Authorization"), -1) {
		f[m[1]] = m[2]
	}
	hash := func(s string) string {
		sum := md5.Sum([]byte(s)) //nolint:gosec // see above
		return hex.EncodeToString(sum[:])
	}
	want := hash(hash(user+":camsim:"+pass) + ":" + digestNonce + ":" + f["nc"] + ":" + f["cnonce"] + ":auth:" + hash(r.Method+":"+r.URL.RequestURI()))
	return f["username"] == user && f["uri"] == r.URL.RequestURI() && f["nonce"] == digestNonce && f["nc"] != "" && f["cnonce"] != "" &&
		subtle.ConstantTimeCompare([]byte(f["response"]), []byte(want)) == 1
}
