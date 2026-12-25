package fal

import (
	"bytes"
	"encoding/binary"
	"errors"
	"image"
	_ "image/gif" // base image dimensions
	_ "image/jpeg"
	_ "image/png"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	// defaultSide is the long side of a picture asked for without a size:
	// every shape fits in the square default, one billed megapixel, so on a
	// per-megapixel model none costs more than 1:1.
	defaultSide = 1024
	// maxOutputPixels caps what one call may ask for.
	maxOutputPixels = 4_000_000
	// maxAspect is the most lopsided shape a ratio resolves to. Past it the
	// short side falls under minSide, which raises it and changes the shape
	// unseen; a ratio beyond it is drawn at this one.
	maxAspect = 4

	// minSide and maxSide are the per-side bounds every FLUX.2 endpoint on fal
	// declares for image_size; out of them fal answers 422.
	minSide = 256
	maxSide = 2560

	// GPT Image's limits on fal (its schema: 655,360 to 8,294,400 px, at most
	// 3:1, sides multiples of 16); 16:9 at 1024×576 is below the area.
	gptImageMinPixels = 655_360
	gptImageMaxRatio  = 3
	// letteringPixels is the area GPT Image draws at without a size, and the
	// most an explicit size gets: about 2 MP (1920×1088 at 16:9). Lettering
	// needs pixels: at 1024×576 the labels of a dense picture got a few pixels
	// per letter and came back garbled. At quality medium it costs next to
	// nothing more.
	letteringPixels = 1920 * 1088
)

var (
	errAspect = errors.New("fal: aspect ratio must be W:H, e.g. 16:9 or 3:1")
	errSize   = errors.New("fal: width and height must be at least 64 pixels and at most 4 megapixels together")
)

// ParseAspect reads an aspect ratio as width over height, held within 4:1
// either way. Every common spelling counts: "16:9", "16x9", "16/9", "2,35:1",
// a bare "2.35". It reports false for a value that is no ratio.
func ParseAspect(ratio string) (aspect float64, ok bool) {
	ratio = strings.ReplaceAll(strings.TrimSpace(ratio), ",", ".")
	left, right := ratio, "1"
	if i := strings.IndexAny(ratio, ":xX×/"); i >= 0 {
		_, size := utf8.DecodeRuneInString(ratio[i:])
		left, right = ratio[:i], ratio[i+size:]
	}
	a, errA := strconv.ParseFloat(strings.TrimSpace(left), 64)
	b, errB := strconv.ParseFloat(strings.TrimSpace(right), 64)
	// Written as "not above zero" so a NaN term fails too.
	if errA != nil || errB != nil || !(a > 0) || !(b > 0) || math.IsInf(a, 0) || math.IsInf(b, 0) {
		return 0, false
	}
	return clampAspect(a / b), true
}

func clampAspect(aspect float64) float64 {
	return min(max(aspect, 1.0/maxAspect), maxAspect)
}

// resolveSize is the pixel size sent to fal for model: aspect is width over
// height, 0 for none (square); w and h are the caller's, 0 for unset. A full
// size wins over the aspect, a partial one completes from it.
func resolveSize(model string, aspect float64, w, h int) (int, int, error) {
	// Bounded before any product: the area check below must not overflow.
	if w < 0 || h < 0 || w > maxOutputPixels || h > maxOutputPixels {
		return 0, 0, errSize
	}
	if aspect == 0 {
		aspect = 1
	}
	explicit := w > 0 || h > 0
	w, h = sizeForAspect(aspect, w, h)
	if isGPTImage(model) && (!explicit || w*h > letteringPixels) {
		scale := math.Sqrt(float64(letteringPixels) / float64(w*h))
		w, h = round16(float64(w)*scale), round16(float64(h)*scale)
	}
	fits := w*h <= maxOutputPixels
	if up, down := align16(w), align16(h); fits && up*down > maxOutputPixels {
		w, h = w/16*16, h/16*16 // the grid must not push a size within the cap over it
	} else {
		w, h = up, down
	}
	if w < 64 || h < 64 || w*h > maxOutputPixels {
		return 0, 0, errSize
	}
	w, h = clampToModel(model, w, h)
	return w, h, nil
}

// sizeForAspect completes a size from the shape. Without a size the long side
// is defaultSide and the short one goes to the nearest 16 px grid line, not
// the next: rounded up, an edit of an image drew its shape a little squarer
// each time.
func sizeForAspect(aspect float64, w, h int) (int, int) {
	switch {
	case w == 0 && h == 0 && aspect >= 1:
		return defaultSide, round16(defaultSide / aspect)
	case w == 0 && h == 0:
		return round16(defaultSide * aspect), defaultSide
	case h == 0:
		return w, max(1, int(float64(w)/aspect))
	case w == 0:
		return max(1, int(float64(h)*aspect)), h
	}
	return w, h
}

// clampToModel fits (w, h) into what the model's endpoint takes, scaling down
// proportionally first and only then raising a side below the floor: in that
// order the floor can never push the area back over the cap. GPT Image is
// then held to 3:1 and raised to its least area, keeping the shape.
func clampToModel(model string, w, h int) (int, int) {
	if longest := max(w, h); longest > maxSide {
		w, h = max(1, w*maxSide/longest), max(1, h*maxSide/longest)
	}
	w, h = max(w, minSide), max(h, minSide)
	if !isGPTImage(model) {
		return align16(w), align16(h)
	}
	w, h = max(w, (h+gptImageMaxRatio-1)/gptImageMaxRatio), max(h, (w+gptImageMaxRatio-1)/gptImageMaxRatio)
	if w*h < gptImageMinPixels {
		scale := math.Sqrt(float64(gptImageMinPixels) / float64(w*h))
		w, h = int(math.Ceil(float64(w)*scale)), int(math.Ceil(float64(h)*scale))
	}
	return align16(w), align16(h)
}

// align16 is v on the 16 px grid, rounded up.
func align16(v int) int {
	return (v + 15) / 16 * 16
}

// round16 is v to the nearest multiple of 16, at least 16.
func round16(v float64) int {
	return max(16, int(math.Round(v/16))*16)
}

// dimensions reads an image's width and height from its header (PNG, JPEG,
// GIF, WebP); 0, 0 when it cannot.
func dimensions(img []byte) (int, int) {
	if cfg, _, err := image.DecodeConfig(bytes.NewReader(img)); err == nil {
		return cfg.Width, cfg.Height
	}
	return webpDimensions(img)
}

// webpDimensions reads a WebP header: the standard library decodes none.
func webpDimensions(b []byte) (int, int) {
	if len(b) < 30 || string(b[:4]) != "RIFF" || string(b[8:12]) != "WEBP" {
		return 0, 0
	}
	switch string(b[12:16]) {
	case "VP8X":
		return 1 + (int(b[24]) | int(b[25])<<8 | int(b[26])<<16), 1 + (int(b[27]) | int(b[28])<<8 | int(b[29])<<16)
	case "VP8 ":
		if b[23] != 0x9d || b[24] != 0x01 || b[25] != 0x2a {
			return 0, 0
		}
		return int(binary.LittleEndian.Uint16(b[26:]) & 0x3fff), int(binary.LittleEndian.Uint16(b[28:]) & 0x3fff)
	case "VP8L":
		if b[20] != 0x2f {
			return 0, 0
		}
		bits := binary.LittleEndian.Uint32(b[21:])
		return 1 + int(bits&0x3fff), 1 + int(bits>>14&0x3fff)
	}
	return 0, 0
}
