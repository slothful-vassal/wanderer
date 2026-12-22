// check runs a frozen positive corpus through the default, full-only Worker.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"image"
	"image/color"
	_ "image/png"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"time"

	_ "golang.org/x/image/webp"
)

const (
	maxImage  = 20 << 20
	maxHeader = 4096
	corpusSHA = "ca4f118b6716409adcb1eafed0e590ef0cc5e260c34ea817a8c2a5e985b763ef"
)

//go:embed allowlist.json
var allowlist []byte

type output struct {
	Name   string   `json:"name"`
	Format string   `json:"format"`
	Width  int      `json:"width"`
	Height int      `json:"height"`
	Edge   int      `json:"edge,omitempty"`
	Bytes  int      `json:"bytes"`
	MS     *float64 `json:"ms"`
}

type header struct {
	InitMS      *float64 `json:"worker_init_ms"`
	InputBytes  int      `json:"input_bytes"`
	InputWidth  int      `json:"input_width"`
	InputHeight int      `json:"input_height"`
	Orientation int      `json:"input_orientation,omitempty"`
	Color       string   `json:"color,omitempty"`
	Outputs     []output `json:"outputs"`
}

type fixture struct {
	Name         string   `json:"name"`
	SHA          string   `json:"sha256"`
	Kind         string   `json:"kind"`
	Format       string   `json:"format"`
	Bytes        int      `json:"bytes"`
	Width        int      `json:"width"`
	Height       int      `json:"height"`
	OutputWidth  int      `json:"output_width"`
	OutputHeight int      `json:"output_height"`
	Orientation  int      `json:"orientation"`
	Color        string   `json:"color"`
	Markers      []string `json:"markers"`
}

func sha(data []byte) string { return fmt.Sprintf("%x", sha256.Sum256(data)) }

// Check all names, bytes and digests before launching any Worker. Retain the
// exact checked bytes, not a second read of the path later.
func loadCorpus(dir string) ([]fixture, [][]byte, error) {
	var fixtures []fixture
	d := json.NewDecoder(bytes.NewReader(allowlist))
	d.DisallowUnknownFields()
	if d.Decode(&fixtures) != nil || d.Decode(new(any)) != io.EOF || len(fixtures) != 34 {
		return nil, nil, errors.New("expected the frozen 34-row allowlist")
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != len(fixtures) {
		return nil, nil, errors.New("unexpected corpus inventory")
	}
	var pins bytes.Buffer
	var total int
	data := make([][]byte, len(fixtures))
	seen := make(map[string]bool)
	counts := make(map[[2]string]int)
	for i, f := range fixtures {
		entry := entries[i] // os.ReadDir provides name order on every platform.
		if entry.Name() != f.Name || !entry.Type().IsRegular() ||
			f.Bytes < 1 || f.Bytes > maxImage || seen[f.SHA] {
			return nil, nil, errors.New("unexpected corpus inventory")
		}
		file, err := os.Open(filepath.Join(dir, f.Name))
		if err != nil {
			return nil, nil, fmt.Errorf("cannot open fixture %s", f.Name)
		}
		data[i], err = io.ReadAll(io.LimitReader(file, int64(f.Bytes)+1))
		closeErr := file.Close()
		if err != nil || closeErr != nil || len(data[i]) != f.Bytes || sha(data[i]) != f.SHA {
			return nil, nil, fmt.Errorf("size or pin differs for %s", f.Name)
		}
		fmt.Fprintf(&pins, "%s  %s\n", f.SHA, f.Name)
		total += len(data[i])
		seen[f.SHA] = true
		counts[[2]string{f.Kind, f.Format}]++
	}
	if sha(pins.Bytes()) != corpusSHA || total != 21327282 || len(counts) != 4 ||
		counts[[2]string{"copy", "png"}] != 15 || counts[[2]string{"copy", "webp"}] != 10 ||
		counts[[2]string{"sanitize", "png"}] != 5 || counts[[2]string{"sanitize", "webp"}] != 4 {
		return nil, nil, errors.New("corpus summary differs")
	}
	return fixtures, data, nil
}

// One length-prefixed, bounded header and one complete body with no extra
// bytes. Timings and still encoded sizes are not fixed to an archive.
func checkFrame(frame []byte, f fixture) ([]byte, error) {
	if len(frame) < 4 {
		return nil, errors.New("missing frame length")
	}
	n, rest := binary.BigEndian.Uint32(frame[:4]), frame[4:]
	if n == 0 || n > maxHeader || int(n) > len(rest) {
		return nil, errors.New("incorrect frame length")
	}
	var h header
	d := json.NewDecoder(bytes.NewReader(rest[:n]))
	d.DisallowUnknownFields()
	if d.Decode(&h) != nil || d.Decode(new(any)) != io.EOF || len(h.Outputs) != 1 ||
		h.InitMS == nil || *h.InitMS < 0 {
		return nil, errors.New("unexpected frame header")
	}
	body, o := rest[n:], h.Outputs[0]
	if h.InputBytes != f.Bytes || h.InputWidth != f.Width || h.InputHeight != f.Height ||
		h.Orientation != f.Orientation || h.Color != f.Color ||
		o.Name != "full."+f.Format || o.Format != f.Format || o.Edge != 0 ||
		o.Width != f.OutputWidth || o.Height != f.OutputHeight || o.Bytes <= 0 ||
		o.Bytes > maxImage || o.Bytes != len(body) || o.MS == nil || *o.MS < 0 {
		return nil, errors.New("unexpected full-only report, geometry or body length")
	}
	return body, nil
}

func decodeImage(data []byte, format string, size image.Point) (image.Image, error) {
	cfg, kind, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || kind != format || cfg.Width != size.X || cfg.Height != size.Y {
		return nil, errors.New("wrong image format or geometry in codec header")
	}
	im, kind, err := image.Decode(bytes.NewReader(data))
	if err != nil || kind != format || im.Bounds() != (image.Rectangle{Max: size}) {
		return nil, errors.New("image did not decode at expected geometry")
	}
	return im, nil
}

func clockwise(p image.Point, height int) image.Point {
	return image.Pt(height-1-p.Y, p.X)
}

// Q's coarse orientation signature, not an RGB equality/quality test.
// In particular the opaque fixture needs more than a rotated alpha check.
func orientationSignature(in, out image.Image) bool {
	w, h := in.Bounds().Dx(), in.Bounds().Dy()
	var squared [4]int64
	var channels int
	for y := range h {
		for x := range w {
			p := color.NRGBAModel.Convert(in.At(x, y)).(color.NRGBA)
			if p.A < 128 {
				continue
			}
			for i, q := range [...]image.Point{clockwise(image.Pt(x, y), h),
				image.Pt(y, w-1-x), image.Pt(y, x), image.Pt(h-1-y, w-1-x)} {
				c := color.NRGBAModel.Convert(out.At(q.X, q.Y)).(color.NRGBA)
				for _, d := range [...]int{int(p.R) - int(c.R), int(p.G) - int(c.G), int(p.B) - int(c.B)} {
					squared[i] += int64(d * d)
				}
			}
			channels += 3
		}
	}
	count := int64(channels)
	if count == 0 || squared[0] > 1600*count {
		return false
	}
	for _, score := range squared[1:] {
		if score <= max(1000*count, 4*squared[0]) {
			return false
		}
	}
	return true
}

func checkBody(src, body []byte, f fixture) error {
	if f.Kind == "copy" {
		// All animation structure (including single frame, loop and poster
		// where present in the pinned input) is covered by byte equality.
		if !bytes.Equal(src, body) {
			return errors.New("animation bytes differ")
		}
		return nil
	}
	in, err := decodeImage(src, f.Format, image.Pt(f.Width, f.Height))
	if err != nil {
		return fmt.Errorf("input: %w", err)
	}
	out, err := decodeImage(body, f.Format, image.Pt(f.OutputWidth, f.OutputHeight))
	if err != nil {
		return fmt.Errorf("output: %w", err)
	}
	for _, marker := range f.Markers {
		if !bytes.Contains(src, []byte(marker)) || bytes.Contains(body, []byte(marker)) {
			return errors.New("synthetic metadata marker not removed")
		}
	}
	if bytes.Contains(body, []byte("private-probe-1568")) {
		return errors.New("synthetic metadata marker present")
	}
	for y := range f.Height {
		for x := range f.Width {
			p, q := image.Pt(x, y), image.Pt(x, y)
			if f.Orientation == 6 {
				q = clockwise(p, f.Height)
			}
			_, _, _, a := in.At(p.X, p.Y).RGBA()
			_, _, _, b := out.At(q.X, q.Y).RGBA()
			// The Worker outputs 8-bit sRGB, including for the 16-bit PNG.
			if a>>8 != b>>8 {
				return errors.New("decoded alpha differs at output precision")
			}
		}
	}
	if f.Orientation == 6 && !orientationSignature(in, out) {
		return errors.New("clockwise orientation signature differs")
	}
	return nil
}

type bounded struct {
	data  bytes.Buffer
	limit int
}

func (b *bounded) Write(p []byte) (int, error) {
	if len(p) > b.limit-b.data.Len() {
		return 0, errors.New("Worker pipe limit exceeded")
	}
	return b.data.Write(p)
}

// No flags, no retries, and no raw output or command errors in the logs.
func invoke(worker, dllDir string, input []byte) ([]byte, int, int, error) {
	dir, err := os.MkdirTemp("", "photo-05-")
	if err != nil {
		return nil, -1, 0, errors.New("cannot prepare Worker scratch")
	}
	defer os.RemoveAll(dir)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, worker)
	cmd.WaitDelay = 2 * time.Second
	cmd.Dir = dir
	cmd.Env = []string{"LC_ALL=C", "HOME=" + dir, "TMPDIR=" + dir, "VIPS_CONCURRENCY=1", "GOMAXPROCS=2"}
	if runtime.GOOS == "windows" {
		cmd.Env = append(cmd.Env, "SystemRoot="+os.Getenv("SystemRoot"), "PATH="+dllDir, "TEMP="+dir, "TMP="+dir)
	}
	stdout, stderr := bounded{limit: maxImage + maxHeader + 4}, bounded{limit: 8 << 10}
	cmd.Stdin, cmd.Stdout, cmd.Stderr = bytes.NewReader(input), &stdout, &stderr
	runErr := cmd.Run()
	exit := -1
	if cmd.ProcessState != nil {
		exit = cmd.ProcessState.ExitCode()
	}
	switch {
	case ctx.Err() != nil:
		return nil, exit, stderr.data.Len(), errors.New("Worker time limit exceeded")
	case runErr != nil || exit != 0:
		return nil, exit, stderr.data.Len(), errors.New("Worker did not complete successfully")
	case stderr.data.Len() != 0:
		return nil, exit, stderr.data.Len(), errors.New("Worker stderr was not empty")
	}
	return stdout.data.Bytes(), exit, 0, nil
}

func probe(worker, corpus, dllDir string) error {
	fixtures, data, err := loadCorpus(corpus)
	if err != nil {
		return err
	}
	fmt.Printf("checker=%s %s/%s corpus_sha256=%s files=34 bytes=21327282\n", runtime.Version(), runtime.GOOS, runtime.GOARCH, corpusSHA)
	var copies, stills, failures, exitZero, emptyStderr int
	for i, f := range fixtures {
		frame, exit, stderr, err := invoke(worker, dllDir, data[i])
		if err == nil {
			emptyStderr++
			var body []byte
			body, err = checkFrame(frame, f)
			if err == nil {
				err = checkBody(data[i], body, f)
			}
		}
		if exit == 0 {
			exitZero++
		}
		fmt.Printf("%s %s sha256=%s exit=%d stderr_captured_bytes=%d ", f.Name, f.Kind, f.SHA, exit, stderr)
		switch {
		case err != nil:
			failures++
			fmt.Printf("FAIL: %s\n", err)
		case f.Kind == "copy":
			copies++
			fmt.Println("PASS animation_byte_equality")
		default:
			stills++
			fmt.Printf("PASS decode_geometry_alpha8 orientation=%d color=%s markers_checked=%d\n", f.Orientation, f.Color, len(f.Markers))
		}
	}
	fmt.Printf("summary animations=%d stills=%d failed=%d exit_zero=%d exit_zero_empty_stderr=%d\n", copies, stills, failures, exitZero, emptyStderr)
	if failures != 0 {
		return errors.New("positive corpus did not pass")
	}
	return nil
}

func main() {
	dllDir := flag.String("dll-dir", "", "absolute verified libvips bin directory (Windows only)")
	flag.Parse()
	if flag.NArg() != 2 || (runtime.GOOS == "windows" && !filepath.IsAbs(*dllDir)) ||
		(runtime.GOOS != "windows" && *dllDir != "") {
		fmt.Fprintln(os.Stderr, "usage: check [-dll-dir <libvips bin>] <Worker binary> <corpus>")
		os.Exit(2)
	}
	worker, err := filepath.Abs(flag.Arg(0))
	if err != nil {
		fmt.Fprintln(os.Stderr, "cannot resolve Worker binary")
		os.Exit(1)
	}
	if err := probe(worker, flag.Arg(1), *dllDir); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
