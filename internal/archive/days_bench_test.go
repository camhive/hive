package archive

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// benchArchive writes 30 days of two streams at 10-minute segments (8 640
// files) and the live segment of each, in day directories last changed an
// hour ago, and indexes it.
func benchArchive(b *testing.B) (*Index, string) {
	b.Helper()
	idx := newIndex(b)
	root := b.TempDir()
	data := segmentBytes(b, nil, 1)
	ago := time.Now().Add(-time.Hour)
	for _, stream := range []string{"main", "sub"} {
		dir := filepath.Join(root, "cam_a", stream)
		for d := range 30 {
			day := t0.AddDate(0, 0, d)
			dayDir := filepath.Join(dir, day.Format(dayLayout))
			if err := os.MkdirAll(dayDir, 0o750); err != nil {
				b.Fatal(err)
			}
			for k := range 144 {
				if err := os.WriteFile(filepath.Join(dayDir, formatFileTime(day.Add(time.Duration(k)*10*time.Minute))+".mp4"), data, 0o600); err != nil {
					b.Fatal(err)
				}
			}
			_ = os.Chtimes(dayDir, ago, ago)
		}
		if err := os.WriteFile(filepath.Join(dir, formatFileTime(t0.AddDate(0, 0, 30))+".mp4"), data, 0o600); err != nil {
			b.Fatal(err)
		}
	}
	if _, err := idx.Reconcile(context.Background(), root); err != nil {
		b.Fatal(err)
	}
	return idx, root
}

// The minute's reconcile of 30 days: Reconcile reads everything (what every
// minute did before #173), Refresh what may have changed.
func BenchmarkMinuteReconcile(b *testing.B) {
	idx, root := benchArchive(b)
	var dirs, stats int
	idx.readDir = func(dir string) ([]os.DirEntry, error) {
		dirs++
		entries, err := os.ReadDir(dir)
		stats += len(entries) // each entry's Info is an lstat
		return entries, err
	}
	for _, bc := range []struct {
		name string
		run  func(context.Context, string) (Report, error)
	}{{"full", idx.Reconcile}, {"refresh", idx.Refresh}} {
		b.Run(bc.name, func(b *testing.B) {
			dirs, stats = 0, 0
			for b.Loop() {
				if _, err := bc.run(context.Background(), root); err != nil {
					b.Fatal(err)
				}
			}
			b.ReportMetric(float64(dirs)/float64(b.N), "dirs/op")
			b.ReportMetric(float64(stats)/float64(b.N), "entries/op")
		})
	}
}
