package main

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/camhive/hive/internal/domain/camera"
	"github.com/camhive/hive/internal/pull"
	"github.com/camhive/hive/internal/store"
	"github.com/camhive/hive/internal/video"
)

// logins is what this hive knows of how each camera takes its login (ADR-0017,
// decision 10), for whoever sends one: the pulls and the snapshots. What the
// store did not take, on a full disk say, holds here while the hive runs.
type logins struct {
	*store.Cameras
	log *slog.Logger

	mu    sync.Mutex
	taken map[camera.ID]int // with Digest: the last login_epoch that was
}

func newLogins(cams *store.Cameras, log *slog.Logger) *logins {
	return &logins{Cameras: cams, log: log, taken: map[camera.ID]int{}}
}

// Get returns the Camera as the store has it, and what the store does not know
// yet about Digest. Each time it tries to store that after all.
func (l *logins) Get(ctx context.Context, id camera.ID) (camera.Camera, error) {
	c, err := l.Cameras.Get(ctx, id)
	if err != nil || c.DigestLogin || !l.tookWithDigest(c) {
		return c, err
	}
	_ = l.RememberDigest(ctx, c.ID, c.LoginEpoch) // remember has logged why it cannot
	c.DigestLogin = true
	return c, nil
}

func (l *logins) tookWithDigest(c camera.Camera) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	epoch, ok := l.taken[c.ID]
	return ok && epoch == c.LoginEpoch
}

// of is asked before each session with a camera. What a camera does now
// belongs to the login that it was read with: the owner may enter another one
// meanwhile.
func (l *logins) of(id video.CameraID) (pull.Login, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := l.Get(ctx, camera.ID(id))
	if err != nil {
		return pull.Login{}, err
	}
	return pull.Login{Digest: c.DigestLogin, Remember: func() { l.remember(c) }}, nil
}

func (l *logins) remember(c camera.Camera) {
	l.mu.Lock()
	if epoch, ok := l.taken[c.ID]; !ok || epoch < c.LoginEpoch { // not a late answer to an old login
		l.taken[c.ID] = c.LoginEpoch
	}
	l.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := l.RememberDigest(ctx, c.ID, c.LoginEpoch); err != nil {
		l.log.Error("the camera took its login with Digest, and the hive could not store that; it knows it until it stops, and tries again with each connection", "camera", c.ID, "err", err)
	}
}
