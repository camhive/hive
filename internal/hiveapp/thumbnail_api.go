package hiveapp

import (
	"errors"
	"net/http"
	"strconv"

	"github.com/camhive/hive/internal/archive"
	"github.com/camhive/hive/internal/auth"
	"github.com/camhive/hive/internal/domain/camera"
)

// thumbnail answers the picture of an Object event (ADR-0025 decision 4) to
// whoever may play that Camera's archive, and to nobody while the archive is
// locked: the archive itself still reads a picture that is not sealed yet. It
// does not count as playback for the automatic lock (#147): a page left open
// on the timeline would keep the archive unlocked.
func (a *api) thumbnail(w http.ResponseWriter, r *http.Request) {
	if a.archiveLocked(w) {
		return
	}
	if a.d.Store == nil || a.d.Thumbnails == nil {
		writeError(w, http.StatusServiceUnavailable, "not_ready", "archive is not initialised")
		return
	}
	id, ok := cameraScope(w, r, auth.ActionArchive)
	if !ok {
		return
	}
	jpeg, err := a.readThumbnail(r, id)
	switch {
	case lockedError(w, err):
	case errors.Is(err, archive.ErrNoThumbnail), errors.Is(err, archive.ErrInvalidThumbnail):
		writeError(w, http.StatusNotFound, "no_thumbnail", "there is no picture of this event")
	case err != nil:
		a.internal(w, err)
	default:
		w.Header().Set("Content-Type", "image/jpeg")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("Content-Length", strconv.Itoa(len(jpeg)))
		_, _ = w.Write(jpeg)
	}
}

// readThumbnail is the picture of the Event the path names, if that is one of
// the Camera's. It looks beside the footage of both Streams: the picture lies
// with the one that was analysed, and the owner may have added or removed the
// sub stream since.
func (a *api) readThumbnail(r *http.Request, id string) ([]byte, error) {
	event, _ := strconv.ParseInt(r.PathValue("event"), 10, 64) // no number: an id that no Event has
	e, ok, err := a.d.Store.Events().Get(r.Context(), event)
	if err != nil {
		return nil, err
	}
	if !ok || e.Camera != id {
		return nil, archive.ErrNoThumbnail
	}
	jpeg, err := a.d.Thumbnails(id, string(camera.Sub), e.At, e.ID)
	if errors.Is(err, archive.ErrNoThumbnail) {
		return a.d.Thumbnails(id, string(camera.Main), e.At, e.ID)
	}
	return jpeg, err
}
