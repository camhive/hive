package detect

import (
	"bytes"
	"image"
	"image/jpeg"
)

// maxPicture is the largest Picture of a Decision in bytes.
const maxPicture = 64 << 10

// encodeCrop makes a JPEG of at most limit bytes from the sidecar's raw RGB
// (checked: width × height × 3 bytes), at a lower quality where it must; nil
// when none is small enough.
func encodeCrop(rgb []byte, width, height, limit int) []byte {
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for i := range width * height {
		copy(img.Pix[4*i:], rgb[3*i:3*i+3])
		img.Pix[4*i+3] = 0xff
	}
	for quality := 80; quality > 0; quality -= 20 {
		var b bytes.Buffer
		if err := jpeg.Encode(&b, img, &jpeg.Options{Quality: quality}); err == nil && b.Len() <= limit {
			return b.Bytes()
		}
	}
	return nil
}
