package main

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"
)

// Stdout is one frame: uint32 big-endian JSON size, JSON Result, and
// concatenated image bodies in Result.Outputs order (each exactly Bytes).
// Nonzero exits invalidate the entire frame. Exit 3 (no stdout) means
// a fixture excluded from the static demo.
func main() {
	if err := run(os.Args[1:], os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		if errors.Is(err, ErrAnimated) {
			os.Exit(3)
		}
		os.Exit(1)
	}
}

func run(args []string, in io.Reader, out io.Writer) error {
	mode := "full"
	if len(args) > 0 {
		if len(args) != 1 || (args[0] != "--variants" && args[0] != "--init-probe") {
			return errors.New("usage: photo-worker [--variants | --init-probe]")
		}
		mode = args[0]
	}
	var src []byte
	if mode != "--init-probe" {
		var err error
		src, err = io.ReadAll(io.LimitReader(in, MaxBytes+1))
		if err != nil {
			return err
		}
		if len(src) == 0 || len(src) > MaxBytes {
			return fmt.Errorf("input must be between 1 and %d bytes", MaxBytes)
		}
	}
	start := time.Now()
	if err := Startup(); err != nil {
		return err
	}
	initMS := Millis(start)
	defer Shutdown()
	if mode == "--init-probe" {
		return json.NewEncoder(out).Encode(struct {
			InitMS float64 `json:"worker_init_ms"`
		}{initMS})
	}
	var bodies [][]byte
	res, err := Convert(src, mode == "--variants", func(_ string, data []byte) error {
		bodies = append(bodies, data)
		return nil
	})
	if err != nil {
		return err
	}
	res.InitMS = initMS
	header, err := json.Marshal(res)
	if err != nil {
		return err
	}
	if len(header) > 4096 {
		return errors.New("response header too large")
	}
	if _, err := out.Write(binary.BigEndian.AppendUint32(nil, uint32(len(header)))); err != nil {
		return err
	}
	if _, err := out.Write(header); err != nil {
		return err
	}
	for _, body := range bodies {
		if _, err := out.Write(body); err != nil {
			return err
		}
	}
	return nil
}
