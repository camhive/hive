package detect

import (
	"bytes"
	"image/color"
	"image/jpeg"
	"math/rand/v2"
	"testing"
)

func TestCropBecomesAJPEG(t *testing.T) {
	const w, h = 60, 40 // the left half red, the right half blue
	rgb := make([]byte, 0, w*h*3)
	for range h {
		for x := range w {
			if x < w/2 {
				rgb = append(rgb, 250, 10, 10)
			} else {
				rgb = append(rgb, 10, 10, 250)
			}
		}
	}
	img, err := jpeg.Decode(bytes.NewReader(encodeCrop(rgb, w, h, maxPicture)))
	if err != nil {
		t.Fatal(err)
	}
	if b := img.Bounds(); b.Dx() != w || b.Dy() != h {
		t.Fatalf("size %v", b)
	}
	left := color.RGBAModel.Convert(img.At(5, 35)).(color.RGBA)
	right := color.RGBAModel.Convert(img.At(55, 5)).(color.RGBA)
	if left.R < 220 || left.B > 40 || right.B < 220 || right.R > 40 {
		t.Fatalf("left %v, right %v", left, right)
	}
}

// Noise is the worst a crop can be: it compresses badly.
func TestCropStaysUnderItsCap(t *testing.T) {
	rgb := make([]byte, 320*320*3)
	r := rand.New(rand.NewPCG(1, 2))
	for i := range rgb {
		rgb[i] = byte(r.Uint32())
	}
	full := encodeCrop(rgb, 320, 320, 1<<20)
	if len(full) <= maxPicture {
		t.Fatalf("noise takes only %d bytes: nothing is tested", len(full))
	}
	if got := encodeCrop(rgb, 320, 320, len(full)); len(got) != len(full) {
		t.Fatalf("%d bytes where %d are allowed and fit", len(got), len(full))
	}
	got := encodeCrop(rgb, 320, 320, maxPicture)
	if len(got) == 0 || len(got) > maxPicture {
		t.Fatalf("%d bytes, cap %d", len(got), maxPicture)
	}
	if _, err := jpeg.Decode(bytes.NewReader(got)); err != nil {
		t.Fatal(err)
	}
	if got := encodeCrop(rgb, 320, 320, 1000); got != nil {
		t.Fatalf("%d bytes under a cap no quality meets", len(got))
	}
}
