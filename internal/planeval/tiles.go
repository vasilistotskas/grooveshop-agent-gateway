package planeval

import (
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"path/filepath"
)

// bounds is img's size.
func bounds(img image.Image) (int, int) {
	return img.Bounds().Dx(), img.Bounds().Dy()
}

// tile cuts a full-page screenshot into the images a plan request may
// carry: at most caps.MaxImages of at most caps.MaxEdge pixels each way,
// from the top, scaled down as a whole when the page is larger than they
// hold. It answers their file names in dir.
func tile(shot, dir string, caps ImageCaps) ([]string, error) {
	f, err := os.Open(shot)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	src, err := png.Decode(f)
	if err != nil {
		return nil, fmt.Errorf("screenshot: %w", err)
	}
	w, h := bounds(src)
	scale := min(1, float64(caps.MaxEdge)/float64(w),
		float64(caps.MaxImages*caps.MaxEdge)/float64(h))
	if scale < 1 {
		src = shrink(src, max(1, int(float64(w)*scale)),
			max(1, int(float64(h)*scale)))
		w, h = bounds(src)
	}
	var names []string
	for top := 0; top < h; top += caps.MaxEdge {
		part := image.NewRGBA(image.Rect(0, 0, w, min(caps.MaxEdge, h-top)))
		for y := range part.Rect.Dy() {
			for x := range w {
				part.Set(x, y, src.At(src.Bounds().Min.X+x,
					src.Bounds().Min.Y+top+y))
			}
		}
		name := fmt.Sprintf("page-%d.jpg", len(names)+1)
		if err := writeJPEG(filepath.Join(dir, name), part,
			caps.JPEGQuality); err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, nil
}

func writeJPEG(path string, img image.Image, quality int) error {
	f, err := os.Create(path)
	if err != nil {
		return err
	}
	if err := jpeg.Encode(f, img, &jpeg.Options{Quality: quality}); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// shrink is src at w by h, each pixel the average of those it covers.
func shrink(src image.Image, w, h int) image.Image {
	sw, sh := bounds(src)
	origin := src.Bounds().Min
	out := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		y0, y1 := y*sh/h, max((y+1)*sh/h, y*sh/h+1)
		for x := range w {
			x0, x1 := x*sw/w, max((x+1)*sw/w, x*sw/w+1)
			var r, g, b, n uint32
			for sy := y0; sy < y1; sy++ {
				for sx := x0; sx < x1; sx++ {
					cr, cg, cb, _ := src.At(origin.X+sx, origin.Y+sy).RGBA()
					r, g, b, n = r+cr>>8, g+cg>>8, b+cb>>8, n+1
				}
			}
			out.SetRGBA(x, y, color.RGBA{R: uint8(r / n), G: uint8(g / n),
				B: uint8(b / n), A: 0xff})
		}
	}
	return out
}
