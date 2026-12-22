package main

import (
	"bytes"
	"encoding/binary"
	"errors"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"strings"
	"testing"

	"github.com/davidbyttow/govips/v2/vips"
)

func TestMain(m *testing.M) {
	if err := Startup(); err != nil {
		panic(err)
	}
	code := m.Run()
	Shutdown()
	os.Exit(code)
}

func collect(dst map[string][]byte) func(string, []byte) error {
	return func(name string, b []byte) error {
		dst[name] = bytes.Clone(b)
		return nil
	}
}

func TestJPEGOrientsOnceAndStripsPrivateMetadata(t *testing.T) {
	raster := image.NewRGBA(image.Rect(0, 0, 48, 32))
	for y := range 32 {
		for x := range 48 {
			c := color.RGBA{R: 240, A: 255}
			if x >= 24 {
				c = color.RGBA{B: 240, A: 255}
			}
			raster.SetRGBA(x, y, c)
		}
	}
	var raw bytes.Buffer
	if err := jpeg.Encode(&raw, raster, nil); err != nil {
		t.Fatal(err)
	}
	// APP1 EXIF: one little-endian IFD0 orientation entry (6 = clockwise).
	exif := []byte("Exif\x00\x00II\x2a\x00\x08\x00\x00\x00\x01\x00\x12\x01\x03\x00\x01\x00\x00\x00\x06\x00\x00\x00\x00\x00\x00\x00")
	private := []byte("synthetic-private-marker")
	src := append([]byte{0xff, 0xd8}, jpegSegment(0xe1, exif)...)
	src = append(src, jpegSegment(0xe1, append([]byte("http://ns.adobe.com/xap/1.0/\x00"), private...))...)
	src = append(src, jpegSegment(0xfe, private)...)
	src = append(src, raw.Bytes()[2:]...)

	files := map[string][]byte{}
	r, err := Convert(src, true, collect(files))
	if err != nil {
		t.Fatal(err)
	}
	if r.Orientation != 6 || r.InputWidth != 48 || r.InputHeight != 32 || len(r.Outputs) != 1 {
		t.Fatalf("unexpected result: %+v", r)
	}
	jpg := files["full.jpg"]
	im, err := jpeg.Decode(bytes.NewReader(jpg))
	if err != nil {
		t.Fatal(err)
	}
	if im.Bounds().Dx() != 32 || im.Bounds().Dy() != 48 {
		t.Fatal(im.Bounds())
	}
	r1, _, b1, _ := im.At(16, 6).RGBA()
	r2, _, b2, _ := im.At(16, 41).RGBA()
	if r1 <= b1 || r2 >= b2 {
		t.Fatal("rotation put the wrong colours at top/bottom")
	}
	if bytes.Contains(jpg, []byte("Exif\x00")) || bytes.Contains(jpg, private) {
		t.Fatal("private metadata in output")
	}
}

func jpegSegment(marker byte, payload []byte) []byte {
	header := binary.BigEndian.AppendUint16([]byte{0xff, marker}, uint16(len(payload)+2))
	return append(header, payload...)
}

func pngChunk(kind string, data []byte) []byte {
	chunk := append([]byte(kind), data...)
	out := binary.BigEndian.AppendUint32(nil, uint32(len(data)))
	out = append(out, chunk...)
	return binary.BigEndian.AppendUint32(out, crc32.ChecksumIEEE(chunk))
}

func makePNG(t *testing.T, img image.Image) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func withPNGChunk(png []byte, kind string, data []byte) []byte {
	out := append(bytes.Clone(png[:33]), pngChunk(kind, data)...)
	return append(out, png[33:]...)
}

func TestPNGDepthAlphaMetadataAndVariants(t *testing.T) {
	raster := image.NewNRGBA64(image.Rect(0, 0, 1024, 512))
	for y := range 512 {
		for x := range 1024 {
			raster.SetNRGBA64(x, y, color.NRGBA64{R: 0x8080, G: 0x4040, B: 0xffff, A: 0x8080})
		}
	}
	src := withPNGChunk(makePNG(t, raster), "tEXt", []byte("note\x00synthetic-private-marker"))
	files := map[string][]byte{}
	r, err := Convert(src, true, collect(files))
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Outputs) != 3 || r.Outputs[1].Width != 800 || r.Outputs[1].Height != 400 ||
		r.Outputs[2].Width != 400 || r.Outputs[2].Height != 200 {
		t.Fatalf("unexpected variants: %+v", r.Outputs)
	}
	out := files["full.png"]
	if out[24] != 8 || bytes.Contains(out, []byte("synthetic-private-marker")) {
		t.Fatal("PNG bit depth or metadata is wrong")
	}
	im, err := png.Decode(bytes.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	c := color.NRGBAModel.Convert(im.At(0, 0)).(color.NRGBA)
	if c.B != 255 || c.A != 128 || c.R != 128 || c.G != 64 {
		t.Fatalf("16-bit reduction damaged pixel or alpha: %v", c)
	}
	thumb, err := vips.NewImageFromBuffer(files["400.webp"])
	if err != nil {
		t.Fatal(err)
	}
	defer thumb.Close()
	if !thumb.HasAlpha() || thumb.Width() != 400 || thumb.Height() != 200 {
		t.Fatal("WebP variant has wrong size or lacks alpha")
	}
	// That alpha-bearing WebP can also take the full-resolution lossless path.
	r, err = Convert(files["400.webp"], false, collect(files))
	if err != nil || len(r.Outputs) != 1 || !bytes.Contains(files["full.webp"], []byte("VP8L")) {
		t.Fatalf("lossless WebP: %+v, %v", r, err)
	}
}

func TestEmbeddedICCConvertedAndStripped(t *testing.T) {
	profilePath, err := vips.GetGenericGrayGamma22ICCProfilePath()
	if err != nil {
		t.Fatal(err)
	}
	profile, err := os.ReadFile(profilePath)
	if err != nil {
		t.Fatal(err)
	}
	src := image.NewGray(image.Rect(0, 0, 16, 16))
	for i := range src.Pix {
		src.Pix[i] = 128
	}
	var raw bytes.Buffer
	if err := jpeg.Encode(&raw, src, nil); err != nil {
		t.Fatal(err)
	}
	app2 := jpegSegment(0xe2, append([]byte("ICC_PROFILE\x00\x01\x01"), profile...))
	jpg := append(append([]byte{0xff, 0xd8}, app2...), raw.Bytes()[2:]...)
	files := map[string][]byte{}
	r, err := Convert(jpg, false, collect(files))
	if err != nil || r.Color != "embedded-icc-to-srgb" {
		t.Fatalf("ICC conversion: %+v, %v", r, err)
	}
	if bytes.Contains(files["full.jpg"], []byte("ICC_PROFILE")) {
		t.Fatal("embedded profile retained")
	}
	if _, err := jpeg.Decode(bytes.NewReader(files["full.jpg"])); err != nil {
		t.Fatal(err)
	}
}

func TestKnownAnimatedWebPIsExcluded(t *testing.T) {
	src, err := vips.NewImageFromBuffer(makePNG(t, image.NewGray(image.Rect(0, 0, 2, 2))))
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	var still bytes.Buffer
	if err := src.SaveToWriterWebp(&still, vips.NewWebpExportParams()); err != nil {
		t.Fatal(err)
	}
	chunk := func(name string, body []byte) []byte {
		data := append(binary.LittleEndian.AppendUint32([]byte(name), uint32(len(body))), body...)
		if len(body)%2 != 0 {
			data = append(data, 0)
		}
		return data
	}
	// A two-frame animation with the same synthetic 2x2 VP8 frame.
	frame := []byte{0, 0, 0, 0, 0, 0, 1, 0, 0, 1, 0, 0, 50, 0, 0, 0}
	frame = chunk("ANMF", append(frame, still.Bytes()[12:]...))
	content := append([]byte("WEBP"), chunk("VP8X", []byte{2, 0, 0, 0, 1, 0, 0, 1, 0, 0})...)
	content = append(content, chunk("ANIM", make([]byte, 6))...)
	content = append(append(content, frame...), frame...)
	webp := append(binary.LittleEndian.AppendUint32([]byte("RIFF"), uint32(len(content))), content...)
	if _, err := Convert(webp, false, func(string, []byte) error {
		t.Fatal("animated WebP was reduced to a still")
		return nil
	}); !errors.Is(err, ErrAnimated) {
		t.Fatalf("known WebP animation: %v", err)
	}
}

func TestBoundsAnimationAndErrorsDoNotPublish(t *testing.T) {
	p := makePNG(t, image.NewRGBA(image.Rect(0, 0, 1, 1)))
	for _, c := range []struct {
		name string
		src  []byte
		want string
	}{
		{"empty", nil, "between"},
		{"input size", make([]byte, MaxBytes+1), "between"},
		{"side", makePNG(t, image.NewGray(image.Rect(0, 0, maxSide+1, 1))), "dimensions"},
		{"pixels", makePNG(t, image.NewGray(image.Rect(0, 0, 6000, 4001))), "dimensions"},
		{"unsupported", []byte("GIF89a"), "only static"},
		{"corrupt", p[:25], "load"},
		{"apng", withPNGChunk(p, "acTL", []byte{0, 0, 0, 2, 0, 0, 0, 0}), ErrAnimated.Error()},
	} {
		t.Run(c.name, func(t *testing.T) {
			r, err := Convert(c.src, true, func(string, []byte) error {
				t.Fatal("published after invalid input")
				return nil
			})
			if err == nil || !strings.Contains(err.Error(), c.want) || len(r.Outputs) != 0 {
				t.Fatalf("got %+v, %v; wanted %q", r, err, c.want)
			}
		})
	}
	for _, pair := range [][2]int{{maxSide, 1}, {6000, 4000}, {1, maxSide}} {
		if err := checkDimensions(pair[0], pair[1]); err != nil {
			t.Fatal(err)
		}
	}
	var b cappedBuffer
	payload := make([]byte, MaxBytes)
	if n, err := b.Write(payload); n != MaxBytes || err != nil {
		t.Fatalf("exact output bound: n=%d err=%v", n, err)
	}
	if n, err := b.Write([]byte{0}); n != 0 || err == nil {
		t.Fatal("encoded output may exceed limit")
	}
	sinkErr := errors.New("injected disk failure")
	r, err := Convert(p, false, func(string, []byte) error { return sinkErr })
	if !errors.Is(err, sinkErr) || len(r.Outputs) != 0 {
		t.Fatalf("sink failure: %+v, %v", r, err)
	}
}
