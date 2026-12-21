package driver

import (
	"bytes"
	"fmt"
	"image"
	"image/draw"
	"image/jpeg"
	"image/png"
)

// EncodeShot encodes a capture taken by a backend that gets pixels rather
// than a finished image, cropped when crop is given.
func EncodeShot(img image.Image, crop *image.Rectangle, o ShotOptions) (Shot, error) {
	if crop != nil {
		dst := image.NewRGBA(image.Rect(0, 0, crop.Dx(), crop.Dy()))
		draw.Draw(dst, dst.Bounds(), img, crop.Min, draw.Src)
		img = dst
	}
	var buf bytes.Buffer
	shot := Shot{Format: o.Format}
	switch o.Format {
	case "", "png":
		shot.Format = "png"
		if err := png.Encode(&buf, img); err != nil {
			return Shot{}, err
		}
	case "jpeg", "jpg", "webp":
		q := o.Quality
		if q < 1 || q > 100 {
			q = 60
		}
		if o.Format == "webp" {
			shot.Note = "no webp encoder here: JPEG at the same quality"
		}
		shot.Format = "jpeg"
		if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: q}); err != nil {
			return Shot{}, err
		}
	default:
		return Shot{}, fmt.Errorf("format must be webp, jpeg or png")
	}
	shot.Data = buf.Bytes()
	return shot, nil
}
