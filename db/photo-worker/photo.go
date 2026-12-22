// Scratch-only worker experiment, not an upload validator.
package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"time"

	"github.com/davidbyttow/govips/v2/vips"
)

const (
	MaxBytes  = 20 << 20
	maxSide   = 16_384
	maxPixels = 24_000_000
)

var ErrAnimated = errors.New("animation excluded from static demo")

// Startup is for the CLI process only. govips cannot restart after Shutdown.
func Startup() error {
	vips.LoggingSettings(nil, vips.LogLevelWarning)
	return vips.Startup(&vips.Config{ConcurrencyLevel: 1, MaxCacheFiles: 0, MaxCacheMem: 0, MaxCacheSize: 0})
}

func Shutdown() { vips.Shutdown() }

type Output struct {
	Name   string  `json:"name"`
	Format string  `json:"format"`
	Width  int     `json:"width"`
	Height int     `json:"height"`
	Edge   int     `json:"edge,omitempty"`
	Bytes  int     `json:"bytes"`
	MS     float64 `json:"ms"`
}

type Result struct {
	InitMS      float64  `json:"worker_init_ms"`
	InputBytes  int      `json:"input_bytes"`
	InputWidth  int      `json:"input_width,omitempty"`
	InputHeight int      `json:"input_height,omitempty"`
	Orientation int      `json:"input_orientation,omitempty"`
	Color       string   `json:"color,omitempty"`
	Outputs     []Output `json:"outputs"`
}

// Convert runs one job after Startup. The sink only collects image data;
// nothing leaves the worker until every requested output succeeds.
func Convert(src []byte, variants bool, publish func(string, []byte) error) (Result, error) {
	res := Result{InputBytes: len(src), Outputs: []Output{}}
	if len(src) == 0 || len(src) > MaxBytes {
		return res, fmt.Errorf("input must be between 1 and %d bytes", MaxBytes)
	}
	format := vips.DetermineImageType(src)
	start := time.Now()
	var d detection
	var err error
	var img *vips.ImageRef
	params := vips.NewImportParams()
	params.AutoRotate.Set(false)
	params.Access.Set(vips.AccessRandom)
	switch format {
	case vips.ImageTypeJPEG:
	case vips.ImageTypePNG:
		d, err = pngDetection(src)
	case vips.ImageTypeWEBP:
		// The static loader defaults to one page. Reuse that load for a still.
		img, err = vips.LoadImageFromBuffer(src, params)
		if err != nil {
			return res, fmt.Errorf("load WebP header: %w", err)
		}
		defer img.Close()
		d, err = webpDetection(img)
	default:
		return res, errors.New("only static JPEG, PNG and WebP are accepted")
	}
	if err != nil {
		return res, err
	}
	if d.animated {
		if variants {
			return res, ErrAnimated
		}
		if err := validateAnimation(src, format, d); err != nil {
			return res, err
		}
		suffix := "png"
		if format == vips.ImageTypeWEBP {
			suffix = "webp"
		}
		name := "full." + suffix
		if err := publish(name, src); err != nil {
			return res, fmt.Errorf("publish %s: %w", name, err)
		}
		res.InputWidth, res.InputHeight = d.w, d.h
		res.Outputs = append(res.Outputs, Output{name, suffix, d.w, d.h, 0, len(src), Millis(start)})
		return res, nil
	}

	if img == nil {
		img, err = vips.LoadImageFromBuffer(src, params)
		if err != nil {
			return res, fmt.Errorf("load: %w", err)
		}
		defer img.Close()
	}
	res.InputWidth, res.InputHeight, res.Orientation = img.Width(), img.Height(), img.Orientation()
	if img.Pages() > 1 {
		return res, ErrAnimated
	}
	if err := checkDimensions(img.Width(), img.Height()); err != nil {
		return res, err
	}
	if err := img.AutoRotate(); err != nil {
		return res, fmt.Errorf("auto-orient: %w", err)
	}
	if img.HasICCProfile() {
		// Do the profile transform at the source precision. No sRGB
		// input-profile substitution for a broken embedded profile.
		if err := img.TransformICCProfileWithFallback("srgb", ""); err != nil {
			return res, fmt.Errorf("embedded ICC to sRGB: %w", err)
		}
		res.Color = "embedded-icc-to-srgb"
	} else {
		res.Color = "vips-default-no-embedded-icc"
	}
	// libvips performs the colourspace conversion including depth
	// reduction (an unshifted integer cast would clip 16-bit samples).
	if err := img.ToColorSpace(vips.InterpretationSRGB); err != nil {
		return res, fmt.Errorf("8-bit sRGB: %w", err)
	}
	if err := img.RemoveICCProfile(); err != nil {
		return res, fmt.Errorf("remove profile: %w", err)
	}

	save := func(ref *vips.ImageRef, format vips.ImageType, edge int, started time.Time) error {
		out, err := encode(ref, format, edge, started, publish)
		if err != nil {
			return err
		}
		res.Outputs = append(res.Outputs, out)
		return nil
	}
	if err := save(img, format, 0, start); err != nil {
		return res, err
	}
	if variants {
		for _, edge := range [...]int{2048, 1280, 800, 400} {
			if edge >= max(img.Width(), img.Height()) {
				continue
			}
			err := func() error {
				start := time.Now()
				thumb, err := img.Copy()
				if err != nil {
					return err
				}
				defer thumb.Close()
				if err := thumb.ThumbnailWithSize(edge, edge, vips.InterestingNone, vips.SizeDown); err != nil {
					return err
				}
				return save(thumb, vips.ImageTypeWEBP, edge, start)
			}()
			if err != nil {
				return res, fmt.Errorf("variant %d: %w", edge, err)
			}
		}
	}
	return res, nil
}

func checkDimensions(w, h int) error {
	if w < 1 || h < 1 || w > maxSide || h > maxSide || w > maxPixels/h {
		return fmt.Errorf("dimensions %dx%d exceed limits (%d per side, %d pixels)", w, h, maxSide, maxPixels)
	}
	return nil
}

type cappedBuffer struct{ bytes.Buffer }

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if len(p) > MaxBytes-b.Len() {
		return 0, fmt.Errorf("encoded output exceeds %d bytes", MaxBytes)
	}
	return b.Buffer.Write(p)
}

func encode(img *vips.ImageRef, format vips.ImageType, edge int, start time.Time, publish func(string, []byte) error) (Output, error) {
	var data cappedBuffer
	var err error
	var suffix string
	switch format {
	case vips.ImageTypeJPEG:
		p := vips.NewJpegExportParams()
		p.Quality, p.Keep = 90, vips.ForeignKeepNone
		suffix, err = "jpg", img.SaveToWriterJpeg(&data, p)
	case vips.ImageTypePNG:
		p := vips.NewPngExportParams()
		p.Bitdepth, p.Keep = 8, vips.ForeignKeepNone
		suffix, err = "png", img.SaveToWriterPng(&data, p)
	case vips.ImageTypeWEBP:
		p := vips.NewWebpExportParams()
		p.Quality, p.Keep = 90, vips.ForeignKeepNone
		if edge == 0 {
			p.Lossless = img.HasAlpha()
		} else {
			// libwebp encodes alpha losslessly by default even at Q80 RGB.
			p.Quality = 80
		}
		suffix, err = "webp", img.SaveToWriterWebp(&data, p)
	default:
		return Output{}, errors.New("unsupported output format")
	}
	if err != nil {
		return Output{}, fmt.Errorf("encode %s: %w", suffix, err)
	}
	if data.Len() == 0 {
		return Output{}, io.ErrUnexpectedEOF
	}
	name := "full." + suffix
	if edge > 0 {
		name = fmt.Sprintf("%d.%s", edge, suffix)
	}
	if err := publish(name, data.Bytes()); err != nil {
		return Output{}, fmt.Errorf("publish %s: %w", name, err)
	}
	return Output{name, suffix, img.Width(), img.Height(), edge, data.Len(), Millis(start)}, nil
}

func Millis(since time.Time) float64 {
	return float64(time.Since(since).Nanoseconds()) / 1e6
}
