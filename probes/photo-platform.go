// photo-platform is a static compatibility probe, built as a named Go file
// from db/photo-worker to reuse its pinned x/image decoder. It is not an
// upload validator: only tiny synthetic stills and known marker removal are
// checked, not animation, every metadata type, or byte-for-byte codec output.
package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"

	_ "golang.org/x/image/webp"
)

const marker = "wanderer-static-photo-test-marker"

type sample struct {
	x, y int
	want color.NRGBA
}

type fixture struct {
	format, suffix string
	data           []byte
	size, outSize  image.Point
	orientation    int
	before, after  []sample
	tolerance      int
	metadata       []string
}

func makeJPEG() (fixture, error) {
	size := image.Pt(48, 32)
	// Four distinct asymmetric quadrants, sampled away from JPEG edges.
	colors := [...]color.NRGBA{
		{R: 230, G: 30, B: 30, A: 255}, {R: 30, G: 220, B: 30, A: 255},
		{R: 30, G: 30, B: 230, A: 255}, {R: 225, G: 220, B: 30, A: 255},
	}
	im := image.NewNRGBA(image.Rectangle{Max: size})
	for y := range size.Y {
		for x := range size.X {
			im.SetNRGBA(x, y, colors[2*(y/16)+x/24])
		}
	}
	var raw bytes.Buffer
	if err := jpeg.Encode(&raw, im, &jpeg.Options{Quality: 95}); err != nil {
		return fixture{}, err
	}
	// APP1 / little-endian EXIF IFD0: orientation 6 (90 degrees clockwise).
	const exif = "Exif\x00\x00II\x2a\x00\x08\x00\x00\x00\x01\x00\x12\x01\x03\x00\x01\x00\x00\x00\x06\x00\x00\x00\x00\x00\x00\x00"
	jpegSegment := func(kind byte, text string) []byte {
		return append(binary.BigEndian.AppendUint16([]byte{0xff, kind}, uint16(2+len(text))), text...)
	}
	data := append([]byte{0xff, 0xd8}, jpegSegment(0xe1, exif)...)
	data = append(data, jpegSegment(0xfe, marker)...)
	data = append(data, raw.Bytes()[2:]...)
	before := []sample{{12, 8, colors[0]}, {36, 8, colors[1]}, {12, 24, colors[2]}, {36, 24, colors[3]}}
	var after []sample
	for _, p := range before {
		after = append(after, sample{size.Y - 1 - p.y, p.x, p.want})
	}
	return fixture{"jpeg", "jpg", data, size, image.Pt(size.Y, size.X), 6,
		before, after, 20, []string{marker, "Exif\x00", exif}}, nil
}

func makeAlphaFixtures() ([]fixture, error) {
	size := image.Pt(32, 16)
	left, right := color.NRGBA{R: 200, G: 64, B: 32, A: 255}, color.NRGBA{R: 32, G: 64, B: 200, A: 128}
	pixels := []sample{{8, 8, left}, {24, 8, right}}
	im := image.NewNRGBA(image.Rectangle{Max: size})
	for y := range size.Y {
		for x := range size.X {
			c := left
			if x >= size.X/2 {
				c = right
			}
			im.SetNRGBA(x, y, c)
		}
	}
	var raw bytes.Buffer
	if err := png.Encode(&raw, im); err != nil {
		return nil, err
	}
	text := []byte("tEXtnote\x00" + marker)
	chunk := append(binary.BigEndian.AppendUint32(nil, uint32(len(text)-4)), text...)
	chunk = binary.BigEndian.AppendUint32(chunk, crc32.ChecksumIEEE(text))
	// Insert tEXt after IHDR (signature + 25-byte IHDR chunk).
	pngData := append(bytes.Clone(raw.Bytes()[:33]), chunk...)
	pngData = append(pngData, raw.Bytes()[33:]...)

	// Same RGBA raster encoded independently with libwebp 1.5.0
	// WebPEncodeLosslessRGBA(rgba, 32, 16, 128, &out); no Worker output is
	// reused as input. Extend the simple VP8L file with an XMP packet.
	const bareWebP = "UklGRioAAABXRUJQVlA4TB0AAAAvH8ADEA8wQMdCPgjqA/9jCQKBJH/pARaI6H9QLwA="
	bare, err := base64.StdEncoding.DecodeString(bareWebP)
	if err != nil {
		return nil, err
	}
	riffChunk := func(kind string, body []byte) []byte {
		chunk := append(binary.LittleEndian.AppendUint32([]byte(kind), uint32(len(body))), body...)
		if len(body)%2 != 0 {
			chunk = append(chunk, 0)
		}
		return chunk
	}
	xmp := []byte(`<x:xmpmeta xmlns:x="adobe:ns:meta/"><rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#"><rdf:Description xmlns:dc="http://purl.org/dc/elements/1.1/" dc:description="` + marker + `"/></rdf:RDF></x:xmpmeta>`)
	// VP8X: alpha and XMP flags, 24-bit (dimension - 1) fields.
	body := append([]byte("WEBP"), riffChunk("VP8X", []byte{0x14, 0, 0, 0, 31, 0, 0, 15, 0, 0})...)
	body = append(body, bare[12:]...)
	body = append(body, riffChunk("XMP ", xmp)...)
	webpData := append(binary.LittleEndian.AppendUint32([]byte("RIFF"), uint32(len(body))), body...)
	return []fixture{
		{"png", "png", pngData, size, size, 0, pixels, pixels, 2, []string{marker}},
		{"webp", "webp", webpData, size, size, 0, pixels, pixels, 2, []string{marker}},
	}, nil
}

func checkImage(data []byte, format string, size image.Point, pixels []sample, tolerance int) error {
	cfg, kind, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || kind != format || cfg.Width != size.X || cfg.Height != size.Y {
		return errors.New("wrong image format or geometry in codec header")
	}
	im, kind, err := image.Decode(bytes.NewReader(data))
	if err != nil || kind != format || im.Bounds() != (image.Rectangle{Max: size}) {
		return errors.New("image failed to decode at expected geometry")
	}
	for _, p := range pixels {
		got := color.NRGBAModel.Convert(im.At(p.x, p.y)).(color.NRGBA)
		near := func(a, b uint8) bool { d := int(a) - int(b); return -tolerance <= d && d <= tolerance }
		if got.A != p.want.A || !near(got.R, p.want.R) || !near(got.G, p.want.G) || !near(got.B, p.want.B) {
			return fmt.Errorf("unexpected color or alpha at (%d,%d)", p.x, p.y)
		}
	}
	return nil
}

// One bounded frame for the default (full-only) mode. Reject extra bytes or
// records, and don't use the Worker header as the decode size oracle.
func checkFrame(frame []byte, f fixture) error {
	var header struct {
		InputBytes       int `json:"input_bytes"`
		InputWidth       int `json:"input_width"`
		InputHeight      int `json:"input_height"`
		InputOrientation int `json:"input_orientation"`
		Outputs          []struct {
			Name   string `json:"name"`
			Format string `json:"format"`
			Width  int    `json:"width"`
			Height int    `json:"height"`
			Edge   int    `json:"edge"`
			Bytes  int    `json:"bytes"`
		} `json:"outputs"`
	}
	if len(frame) < 4 {
		return errors.New("missing frame length")
	}
	n, rest := binary.BigEndian.Uint32(frame[:4]), frame[4:]
	if n == 0 || n > 4096 || int(n) > len(rest) || json.Unmarshal(rest[:n], &header) != nil {
		return errors.New("invalid frame header")
	}
	if header.InputBytes != len(f.data) || header.InputWidth != f.size.X || header.InputHeight != f.size.Y ||
		(f.orientation != 0 && header.InputOrientation != f.orientation) || len(header.Outputs) != 1 {
		return errors.New("unexpected input report or number of outputs")
	}
	o, imageBytes := header.Outputs[0], rest[n:]
	if o.Name != "full."+f.suffix || o.Format != f.suffix || o.Edge != 0 ||
		o.Width != f.outSize.X || o.Height != f.outSize.Y || o.Bytes <= 0 || o.Bytes != len(imageBytes) {
		return errors.New("unexpected output report or frame body length")
	}
	for _, m := range f.metadata {
		if bytes.Contains(imageBytes, []byte(m)) {
			return errors.New("test metadata retained")
		}
	}
	return checkImage(imageBytes, f.format, f.outSize, f.after, f.tolerance)
}

type bounded struct {
	data     bytes.Buffer
	limit    int
	overflow bool
}

func (b *bounded) Write(p []byte) (int, error) {
	if len(p) > b.limit-b.data.Len() {
		b.overflow = true
		return 0, errors.New("probe pipe limit exceeded")
	}
	return b.data.Write(p)
}

func invoke(worker, dir, dllDir string, input []byte, wantFailure string, check func([]byte) error) error {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, worker)
	cmd.WaitDelay = 2 * time.Second
	cmd.Dir = dir
	cmd.Env = []string{"LC_ALL=C", "HOME=" + dir, "TMPDIR=" + dir}
	if runtime.GOOS == "windows" {
		// Keep runner/Git/other MinGW paths out of DLL resolution. Go
		// supplies SystemRoot automatically if it is not listed here.
		cmd.Env = append(cmd.Env, "PATH="+dllDir, "TEMP="+dir, "TMP="+dir)
	}
	stdout, stderr := bounded{limit: 128 << 10}, bounded{limit: 8 << 10}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(input), &stdout, &stderr
	err := cmd.Run()
	if ctx.Err() != nil {
		return errors.New("Worker timed out")
	}
	if stdout.overflow || stderr.overflow {
		return errors.New("Worker exceeded pipe limit")
	}
	if wantFailure != "" {
		var exit *exec.ExitError
		if !errors.As(err, &exit) || exit.ExitCode() != 1 ||
			stdout.data.Len() != 0 || !bytes.Contains(stderr.data.Bytes(), []byte(wantFailure)) {
			return fmt.Errorf("expected Worker input rejection and empty stdout (process: %v, stdout: %d bytes)", err, stdout.data.Len())
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("Worker process: %w (stderr: %d bytes)", err, stderr.data.Len())
	}
	// Only consume the frame after a clean process exit.
	return check(stdout.data.Bytes())
}

func probe(worker, dllDir string) error {
	// A private, empty current directory for the child, also its scratch.
	dir, err := os.MkdirTemp("", "photo-platform-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	jpg, err := makeJPEG()
	if err != nil {
		return err
	}
	alpha, err := makeAlphaFixtures()
	if err != nil {
		return err
	}
	for _, f := range append([]fixture{jpg}, alpha...) {
		if err := checkImage(f.data, f.format, f.size, f.before, f.tolerance); err != nil {
			return fmt.Errorf("%s source: %w", f.format, err)
		}
		for _, m := range f.metadata {
			if !bytes.Contains(f.data, []byte(m)) {
				return fmt.Errorf("%s source: missing test metadata", f.format)
			}
		}
		if err := invoke(worker, dir, dllDir, f.data, "", func(out []byte) error { return checkFrame(out, f) }); err != nil {
			return fmt.Errorf("%s round trip: %w", f.format, err)
		}
		fmt.Printf("PASS %s: source and output decoded; geometry, pixels and test metadata checked\n", f.format)
	}
	if err := invoke(worker, dir, dllDir, alpha[0].data[:25], "load:", nil); err != nil {
		return fmt.Errorf("truncated PNG: %w", err)
	}
	if err := invoke(worker, dir, dllDir, nil, "input must be between", nil); err != nil {
		return fmt.Errorf("missing input: %w", err)
	}
	fmt.Println("PASS truncated PNG and missing input: exit 1 and zero output bytes")
	return nil
}

func main() {
	dllDir := flag.String("dll-dir", "", "absolute verified libvips bin directory (Windows only)")
	flag.Parse()
	if flag.NArg() != 1 || (runtime.GOOS == "windows" && !filepath.IsAbs(*dllDir)) {
		fmt.Fprintln(os.Stderr, "usage: photo-platform [-dll-dir <libvips bin>] <worker binary>")
		os.Exit(2)
	}
	worker, err := filepath.Abs(flag.Arg(0))
	if err == nil {
		err = probe(worker, *dllDir)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "photo-platform:", err)
		os.Exit(1)
	}
}
