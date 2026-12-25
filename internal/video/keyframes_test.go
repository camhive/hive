package video

import (
	"context"
	"testing"
)

// The engine keeps keyframes of the analysed Stream only, and a pull that
// restarts for another audio setting goes on with the same Ring, so an
// episode being served does not lose its feed.
func TestKeyframesBelongToTheAnalysedStream(t *testing.T) {
	m, err := NewMediaMTX(MediaMTXConfig{ArchiveDir: t.TempDir(), Binary: t.TempDir()}) // never started
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(m.stopPulls)
	const nowhere = "rtsp://127.0.0.1:1/x"
	sub := Source{Camera: "front", Stream: Sub, URL: nowhere, Analyse: true}

	m.startPull(pathName("front", Main), Source{Camera: "front", Stream: Main, URL: nowhere})
	if _, _, ok := m.Keyframes("front"); ok {
		t.Fatal("the main stream is not analysed; it must have no keyframes")
	}
	m.startPull(pathName("front", Sub), sub)
	ring, stream, ok := m.Keyframes("front")
	if !ok || ring == nil || stream != Sub {
		t.Fatal("the analysed Stream must have keyframes")
	}
	if _, _, ok := m.Keyframes("back"); ok {
		t.Fatal("another camera has keyframes")
	}
	sub.Audio = true
	m.startPull(pathName("front", Sub), sub)
	if again, _, _ := m.Keyframes("front"); again != ring {
		t.Fatal("a restarted pull must keep its Ring")
	}
	sub.Analyse = false
	m.startPull(pathName("front", Sub), sub)
	if _, _, ok := m.Keyframes("front"); ok {
		t.Fatal("a Stream no longer analysed must have no keyframes")
	}
	sub.Analyse = true
	m.startPull(pathName("front", Sub), sub)
	if err := m.RemoveSource(context.Background(), "front", Sub); err == nil {
		t.Fatal("the engine is not running")
	}
	if _, _, ok := m.Keyframes("front"); ok {
		t.Fatal("a removed source must have no keyframes")
	}
}
