package commands

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

const (
	photoWorker      = "/usr/local/bin/photo-worker"
	photoTimeout     = 30 * time.Second
	photoMaxBytes    = 20 << 20
	photoHeaderBytes = 4096
	photoStderrBytes = 4096
)

var errPhotoAnimation = errors.New("animation excluded from static demo")

func PhotoDemo() *cobra.Command {
	var out string
	var variants bool
	cmd := &cobra.Command{
		Use:          "photo-demo FILE_OR_DIRECTORY --out NEW_DIRECTORY",
		Short:        "Convert controlled static JPEG/PNG/WebP fixtures without a database",
		Args:         cobra.ExactArgs(1),
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runPhotoDemo(cmd.Context(), args[0], out, variants, cmd.OutOrStdout(), photoWorker, photoTimeout)
		},
	}
	cmd.Flags().StringVar(&out, "out", "", "new directory (must not already exist)")
	cmd.Flags().BoolVar(&variants, "variants", false, "include downscaled WebP variants at 2048/1280/800/400")
	if err := cmd.MarkFlagRequired("out"); err != nil {
		panic(err)
	}
	return cmd
}

type photoOutput struct {
	Name   string  `json:"name"`
	Format string  `json:"format"`
	Width  int     `json:"width"`
	Height int     `json:"height"`
	Edge   int     `json:"edge,omitempty"`
	Bytes  int     `json:"bytes"`
	MS     float64 `json:"ms"`
	body   []byte
}

type photoResult struct {
	InputBytes  int           `json:"input_bytes"`
	InputWidth  int           `json:"input_width,omitempty"`
	InputHeight int           `json:"input_height,omitempty"`
	Orientation int           `json:"input_orientation,omitempty"`
	Color       string        `json:"color,omitempty"`
	InitMS      float64       `json:"worker_init_ms"`
	Outputs     []photoOutput `json:"outputs"`
}

type photoReport struct {
	Input    string  `json:"input"`
	Status   string  `json:"status"`
	Error    string  `json:"error,omitempty"`
	MS       float64 `json:"ms"`
	WorkerMS float64 `json:"worker_ms,omitempty"`
	photoResult
}

func runPhotoDemo(ctx context.Context, input, out string, variants bool, report io.Writer, worker string, timeout time.Duration) error {
	info, err := os.Lstat(input)
	if err != nil {
		return err
	}
	var paths []string
	switch {
	case info.IsDir():
		entries, err := os.ReadDir(input)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if entry.Type().IsRegular() {
				paths = append(paths, filepath.Join(input, entry.Name()))
			}
		}
	case info.Mode().IsRegular():
		paths = append(paths, input)
	default:
		return errors.New("input must be a regular file or directory (no symlinks)")
	}
	if len(paths) == 0 {
		return errors.New("no regular files in input directory")
	}
	if err := os.Mkdir(out, 0700); err != nil {
		return fmt.Errorf("create new output directory: %w", err)
	}

	enc := json.NewEncoder(report)
	var failed int
	for _, path := range paths {
		if err := ctx.Err(); err != nil {
			return err
		}
		start := time.Now()
		r := photoReport{Input: filepath.Base(path), Status: "ok"}
		src, err := readPhoto(path)
		r.InputBytes = len(src)
		if err == nil {
			startWorker := time.Now()
			result, workerErr := runPhotoWorker(ctx, worker, timeout, src, variants)
			r.WorkerMS = photoMillis(startWorker)
			err = workerErr
			if err == nil {
				r.photoResult = result
				for i := range r.Outputs {
					r.Outputs[i].Name = r.Input + "." + r.Outputs[i].Name
				}
				err = publishPhotoJob(out, r.Outputs)
			}
		}
		switch {
		case errors.Is(err, errPhotoAnimation):
			r.Status, r.Error = "skipped_animation", err.Error()
		case err != nil:
			r.Status, r.Error = "error", err.Error()
			failed++
		}
		if err != nil {
			r.Outputs = []photoOutput{}
		}
		r.MS = photoMillis(start)
		if err := enc.Encode(r); err != nil {
			return fmt.Errorf("write report: %w", err)
		}
	}
	if failed != 0 {
		return fmt.Errorf("photo-demo: %d input(s) failed; see JSON Lines report", failed)
	}
	return nil
}

func readPhoto(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errors.New("not a regular file")
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	openInfo, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !os.SameFile(info, openInfo) {
		return nil, errors.New("input file changed before open")
	}
	if openInfo.Size() > photoMaxBytes {
		return nil, fmt.Errorf("input size %d exceeds %d bytes", openInfo.Size(), photoMaxBytes)
	}
	src, err := io.ReadAll(io.LimitReader(f, photoMaxBytes+1))
	if err == nil && (len(src) == 0 || len(src) > photoMaxBytes) {
		err = fmt.Errorf("input must be between 1 and %d bytes", photoMaxBytes)
	}
	return src, err
}

type photoPipe struct {
	buf   bytes.Buffer
	limit int
	fail  bool
}

func (p *photoPipe) Write(b []byte) (int, error) {
	remaining := p.limit - p.buf.Len()
	if len(b) > remaining && p.fail {
		return 0, errors.New("photo worker stdout exceeds limit")
	}
	// Drain stderr even after truncation; it must not block the worker.
	_, _ = p.buf.Write(b[:min(len(b), remaining)])
	return len(b), nil
}

func runPhotoWorker(parent context.Context, worker string, timeout time.Duration, src []byte, variants bool) (photoResult, error) {
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	var args []string
	maxOutputs := 1
	if variants {
		args = []string{"--variants"}
		maxOutputs = 5
	}
	child := exec.CommandContext(ctx, worker, args...)
	child.Env = []string{"LANG=C", "GOMAXPROCS=2"}
	child.Dir = "/"
	child.WaitDelay = time.Second
	stdout := photoPipe{limit: 4 + photoHeaderBytes + maxOutputs*photoMaxBytes, fail: true}
	stderr := photoPipe{limit: photoStderrBytes}
	child.Stdin, child.Stdout, child.Stderr = bytes.NewReader(src), &stdout, &stderr
	err := child.Run() // includes Wait, also after CommandContext kills on timeout
	if ctx.Err() != nil {
		return photoResult{}, fmt.Errorf("photo worker: %w", ctx.Err())
	}
	if err != nil {
		var exited *exec.ExitError
		if errors.As(err, &exited) && exited.ExitCode() == 3 && stdout.buf.Len() == 0 {
			return photoResult{}, errPhotoAnimation
		}
		if diagnostic := strings.TrimSpace(stderr.buf.String()); diagnostic != "" {
			return photoResult{}, fmt.Errorf("photo worker: %w: %s", err, diagnostic)
		}
		return photoResult{}, fmt.Errorf("photo worker: %w", err)
	}
	result, err := parsePhotoFrame(stdout.buf.Bytes(), len(src), variants)
	if err != nil {
		return photoResult{}, fmt.Errorf("invalid photo worker response: %w", err)
	}
	return result, nil
}

func photoDimensions(w, h int) bool {
	return w > 0 && h > 0 && w <= 16_384 && h <= 16_384 && w <= 24_000_000/h
}

func parsePhotoFrame(frame []byte, inputBytes int, variants bool) (photoResult, error) {
	var res photoResult
	if len(frame) < 4 {
		return res, io.ErrUnexpectedEOF
	}
	headerSize := int(binary.BigEndian.Uint32(frame[:4]))
	frame = frame[4:]
	if headerSize < 1 || headerSize > photoHeaderBytes || len(frame) < headerSize {
		return res, errors.New("invalid header size")
	}
	if err := json.Unmarshal(frame[:headerSize], &res); err != nil {
		return res, err
	}
	if res.InputBytes != inputBytes || !photoDimensions(res.InputWidth, res.InputHeight) ||
		res.InitMS < 0 || len(res.Outputs) < 1 || len(res.Outputs) > 5 {
		return res, errors.New("invalid job summary")
	}
	frame = frame[headerSize:]
	full := res.Outputs[0]
	w, h := res.InputWidth, res.InputHeight
	if res.Orientation >= 5 && res.Orientation <= 8 {
		w, h = h, w
	}
	if (full.Format != "jpg" && full.Format != "png" && full.Format != "webp") ||
		full.Name != "full."+full.Format || full.Edge != 0 || full.Width != w || full.Height != h {
		return res, errors.New("invalid full-size descriptor")
	}
	edges := []int{0}
	if variants {
		for _, edge := range [...]int{2048, 1280, 800, 400} {
			if edge < max(w, h) {
				edges = append(edges, edge)
			}
		}
	}
	if len(res.Outputs) != len(edges) {
		return res, errors.New("unexpected output count")
	}
	for i := range res.Outputs {
		o := &res.Outputs[i]
		edge := edges[i]
		if i > 0 && (o.Edge != edge || o.Name != fmt.Sprintf("%d.webp", edge) ||
			o.Format != "webp" || max(o.Width, o.Height) != edge || o.Width > w || o.Height > h) {
			return res, errors.New("invalid variant descriptor")
		}
		if !photoDimensions(o.Width, o.Height) || o.MS < 0 ||
			o.Bytes < 1 || o.Bytes > photoMaxBytes || len(frame) < o.Bytes {
			return res, errors.New("invalid output size or dimensions")
		}
		o.body, frame = frame[:o.Bytes:o.Bytes], frame[o.Bytes:]
	}
	if len(frame) != 0 {
		return res, errors.New("trailing bytes")
	}
	return res, nil
}

// Stage the complete job before linking any output. No links replace existing
// paths. A failed commit rolls back only the links created for this job.
func publishPhotoJob(dir string, outputs []photoOutput) error {
	stage, err := os.MkdirTemp(dir, ".photo-demo-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	for _, o := range outputs {
		if err := os.WriteFile(filepath.Join(stage, o.Name), o.body, 0600); err != nil {
			return err
		}
	}
	for i, o := range outputs {
		if err := os.Link(filepath.Join(stage, o.Name), filepath.Join(dir, o.Name)); err != nil {
			for _, linked := range outputs[:i] {
				err = errors.Join(err, os.Remove(filepath.Join(dir, linked.Name)))
			}
			return err
		}
	}
	return nil
}

func photoMillis(since time.Time) float64 {
	return float64(time.Since(since).Nanoseconds()) / 1e6
}
