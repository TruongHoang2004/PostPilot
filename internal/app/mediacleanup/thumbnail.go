package mediacleanup

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	_ "image/gif" // decoders for the accepted image types (internal/mediatype)
	"image/jpeg"
	_ "image/png"

	"golang.org/x/image/draw"
	_ "golang.org/x/image/webp"
)

// ThumbnailWidth is the width of a post thumbnail in pixels (narrower images keep their size).
const ThumbnailWidth = 320

const thumbnailQuality = 80

// maxSourcePixels refuses decoding images whose header claims a huge canvas (decompression bombs).
const maxSourcePixels = 50_000_000

// Thumbnail decodes a JPEG, PNG, GIF or WebP image and returns it as a JPEG ThumbnailWidth pixels wide,
// keeping the aspect ratio. Transparent areas become white.
func Thumbnail(data []byte) ([]byte, error) {
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("unsupported image: %w", err)
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width*cfg.Height > maxSourcePixels {
		return nil, fmt.Errorf("image size %dx%d not accepted", cfg.Width, cfg.Height)
	}
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("decode image: %w", err)
	}
	b := src.Bounds()
	w, h := b.Dx(), b.Dy()
	if w > ThumbnailWidth {
		h = max(1, h*ThumbnailWidth/w)
		w = ThumbnailWidth
	}
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(dst, dst.Bounds(), image.NewUniform(color.White), image.Point{}, draw.Src)
	draw.CatmullRom.Scale(dst, dst.Bounds(), src, b, draw.Over, nil)
	var out bytes.Buffer
	if err := jpeg.Encode(&out, dst, &jpeg.Options{Quality: thumbnailQuality}); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}
