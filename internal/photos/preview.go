package photos

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
	"io"
	"strings"

	"golang.org/x/image/draw"
	"golang.org/x/sync/semaphore"
)

// Older IDs and uploads without a smaller rendition have only an original.
const PreviewPrefix = "v1."

func PreviewKey(id string) string { return id + ".preview.jpg" }

// Bound aggregate decoded input pixels across concurrent HTTP requests.
const pixelBudget = 16 << 20

var decoderPixels = semaphore.NewWeighted(pixelBudget)

func MakePreview(ctx context.Context, file io.ReadSeeker, config image.Config, size int64, edge int) ([]byte, error) {
	w, h := config.Width, config.Height
	pixels := int64(w) * int64(h)
	if max(w, h) <= edge || pixels > pixelBudget {
		return nil, nil
	}
	if err := decoderPixels.Acquire(ctx, pixels); err != nil {
		return nil, err
	}
	defer decoderPixels.Release(pixels)
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	// The standard decoders discard orientation metadata. Preserve browser
	// rendering for camera images until orientation-aware resizing is supported.
	data, err := io.ReadAll(io.LimitReader(file, size+1))
	if err != nil {
		return nil, err
	}
	if bytes.Contains(data, []byte("Exif\x00\x00")) || bytes.Contains(data, []byte("eXIf")) || bytes.Contains(data, []byte("EXIF")) {
		return nil, nil
	}
	src, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		return nil, err
	}
	long := max(w, h)
	dst := image.NewRGBA(image.Rect(0, 0, max(1, w*edge/long), max(1, h*edge/long)))
	draw.Draw(dst, dst.Bounds(), image.NewUniform(color.White), image.Point{}, draw.Src)
	draw.ApproxBiLinear.Scale(dst, dst.Bounds(), src, src.Bounds(), draw.Over, nil)
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, dst, &jpeg.Options{Quality: 80}); err != nil {
		return nil, err
	}
	if int64(buf.Len()) >= size {
		return nil, nil
	}
	return buf.Bytes(), nil
}

func HasPreview(id string) bool { return strings.HasPrefix(id, PreviewPrefix) }
