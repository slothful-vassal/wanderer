package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"

	"github.com/davidbyttow/govips/v2/vips"
	"github.com/gen2brain/pngn"
	"golang.org/x/image/riff"
	"manael.org/x/image/png"
)

const (
	animSide   = 1024
	animFrames = 24
	animPixels = 4_000_000
)

type detection struct {
	animated     bool
	w, h, frames int
}

func pngDetection(src []byte) (detection, error) {
	animated, err := pngn.Animated(bytes.NewReader(src))
	if err != nil {
		return detection{}, fmt.Errorf("load PNG marker: %w", err)
	}
	r := bytes.NewReader(src)
	c, err := png.DecodeAllConfig(r)
	if err != nil {
		return detection{}, fmt.Errorf("load PNG structure: %w", err)
	}
	if c.Frames < 1 || (!animated && c.Frames != 1) {
		return detection{}, errors.New("PNG detection disagreement")
	}
	if animated && r.Len() != 0 {
		return detection{}, errors.New("PNG animation has bytes after IEND")
	}
	d := detection{animated, c.Config.Width, c.Config.Height, c.Frames}
	if animated {
		if err := d.checkBudget(); err != nil {
			return detection{}, err
		}
		if c.FramePixels > animPixels {
			return detection{}, errors.New("PNG stored-pixel budget exceeded")
		}
	} else if err := checkDimensions(d.w, d.h); err != nil {
		return detection{}, err
	}
	return d, nil
}

func webpLoad(src []byte, n int) (*vips.ImageRef, error) {
	// govips dispatches this type to its dedicated webpload_buffer operation.
	p := vips.NewImportParams()
	p.NumPages.Set(n)
	p.Access.Set(vips.AccessSequential)
	return vips.LoadImageFromBuffer(src, p)
}

func webpDetection(img *vips.ImageRef) (detection, error) {
	var loop, delay, pages bool
	for _, field := range img.GetFields() {
		switch field {
		case "loop":
			loop = true
		case "delay":
			delay = true
		case "n-pages":
			pages = true
		}
	}
	d := detection{loop && delay && pages, img.Width(), img.PageHeight(), img.Pages()}
	if d.frames < 1 || img.Height() != d.h || loop != delay || loop != pages ||
		(!d.animated && d.frames != 1) {
		return detection{}, errors.New("inconsistent WebP loader metadata")
	}
	if d.animated {
		if err := d.checkBudget(); err != nil {
			return detection{}, err
		}
	} else if err := checkDimensions(d.w, d.h); err != nil {
		return detection{}, err
	}
	return d, nil
}

func (d detection) checkBudget() error {
	if d.w < 1 || d.h < 1 || d.w > animSide || d.h > animSide ||
		d.frames < 1 || d.frames > animFrames || d.w*d.h*d.frames > animPixels {
		return fmt.Errorf("animation budget: %dx%d, %d frames", d.w, d.h, d.frames)
	}
	return nil
}

func validateWebPExtent(src []byte) error {
	r := bytes.NewReader(src)
	form, chunks, err := riff.NewReader(r)
	if err != nil {
		return fmt.Errorf("WebP RIFF header: %w", err)
	}
	if form != (riff.FourCC{'W', 'E', 'B', 'P'}) {
		return errors.New("WebP RIFF has wrong form")
	}
	for {
		// Next drains the previous chunk and consumes its padding.
		_, _, _, err := chunks.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("WebP RIFF extent: %w", err)
		}
	}
	if r.Len() != 0 {
		return errors.New("WebP RIFF has bytes after its declared extent")
	}
	return nil
}

func validateAnimation(src []byte, format vips.ImageType, d detection) error {
	switch format {
	case vips.ImageTypePNG:
		a, err := png.DecodeAll(bytes.NewReader(src))
		if err != nil {
			return fmt.Errorf("PNG animation pixels: %w", err)
		}
		if a.Config.Width != d.w || a.Config.Height != d.h || len(a.Frames) != d.frames || a.Default == nil {
			return errors.New("PNG full decode disagrees with configuration")
		}
	case vips.ImageTypeWEBP:
		if err := validateWebPExtent(src); err != nil {
			return err
		}
		img, err := webpLoad(src, -1)
		if err != nil {
			return fmt.Errorf("load all WebP pages: %w", err)
		}
		defer img.Close()
		if img.Width() != d.w || img.PageHeight() != d.h || img.Pages() != d.frames || img.Height() != d.h*d.frames {
			return errors.New("WebP full load disagrees with configuration")
		}
		// webpload_buffer is lazy. Average evaluates the entire tall image
		// using libvips, without copying all pixels back into Go.
		if _, err := img.Average(); err != nil {
			return fmt.Errorf("WebP animation pixels: %w", err)
		}
	default:
		return errors.New("unsupported animation type")
	}
	return nil
}
