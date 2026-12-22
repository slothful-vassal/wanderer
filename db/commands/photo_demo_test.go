package commands

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) == "photo-worker-stub" {
		os.Exit(photoWorkerStub())
	}
	os.Exit(m.Run())
}

// Ordinary in-process test executable re-exec, not a shell script.
func photoWorkerStub() int {
	if len(os.Environ()) != 2 || os.Getenv("LANG") != "C" || os.Getenv("GOMAXPROCS") != "2" ||
		len(os.Args) != 1 {
		return 1
	}
	var input [1]byte
	if _, err := os.Stdin.Read(input[:]); err != nil {
		return 1
	}
	result := photoResult{InputBytes: 1, InputWidth: 1, InputHeight: 1,
		Outputs: []photoOutput{{Name: "full.png", Format: "png", Width: 1, Height: 1, Bytes: 1}}}
	header, _ := json.Marshal(result)
	frame := append(binary.BigEndian.AppendUint32(nil, uint32(len(header))), header...)
	frame = append(frame, 'p')
	switch input[0] {
	case 'A':
		return 3
	case 'B':
		_, _ = os.Stdout.Write(append(frame, 'x'))
	case 'C':
		_, _ = os.Stdout.Write(frame[:len(frame)-1])
	case 'D':
		_, _ = os.Stdout.Write(frame)
		_, _ = fmt.Fprint(os.Stderr, strings.Repeat("x", 3*photoStderrBytes))
		return 9
	case 'E':
		_, _ = os.Stdout.Write(frame)
		_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
		return 1
	case 'F':
		_, _ = os.Stdout.Write(frame)
		time.Sleep(10 * time.Second)
	case 'G':
		signal.Ignore(syscall.SIGPIPE)
		_, _ = os.Stdout.Write(bytes.Repeat([]byte{'x'}, photoMaxBytes+photoHeaderBytes+5))
	case 'H':
		_, _ = os.Stdout.Write(frame)
	default:
		return 1
	}
	return 0
}

func TestPhotoDemoWorkerFailuresAndContinue(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	stub := filepath.Join(base, "photo-worker-stub")
	if err := os.Symlink(exe, stub); err != nil {
		t.Fatal(err)
	}
	in, out := filepath.Join(base, "in"), filepath.Join(base, "out")
	if err := os.Mkdir(in, 0700); err != nil {
		t.Fatal(err)
	}
	for _, key := range "ABCDEFGH" {
		if err := os.WriteFile(filepath.Join(in, string(key)), []byte{byte(key)}, 0600); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PHOTO_STUB_FORBIDDEN_ENV", "synthetic-test-value")
	var report bytes.Buffer
	err = runPhotoDemo(context.Background(), in, out, false, &report, stub, time.Second)
	if err == nil || !strings.Contains(err.Error(), "6 input(s) failed") {
		t.Fatalf("error = %v", err)
	}
	dec := json.NewDecoder(&report)
	for i, want := range []string{"animation excluded", "trailing bytes", "invalid output size",
		"exit status 9", "signal: killed", "context deadline exceeded", "stdout exceeds limit", ""} {
		var r photoReport
		if err := dec.Decode(&r); err != nil {
			t.Fatal(err)
		}
		name := string(rune('A' + i))
		if r.Input != name || !strings.Contains(r.Error, want) || (i < 7 && len(r.Outputs) != 0) {
			t.Fatalf("unexpected report: %+v, wanted %q", r, want)
		}
		if i == 3 && strings.Count(r.Error, "x") > photoStderrBytes+1 {
			t.Fatalf("stderr not bounded")
		}
		if i == 5 && (r.WorkerMS < 900 || r.WorkerMS > 2500) {
			t.Fatalf("timeout took %.1f ms", r.WorkerMS)
		}
		if i == 7 && (r.Status != "ok" || len(r.Outputs) != 1 || r.Outputs[0].Name != "H.full.png") {
			t.Fatalf("next input did not succeed: %+v", r)
		}
		input, err := os.ReadFile(filepath.Join(in, name))
		if err != nil || string(input) != name {
			t.Fatalf("input changed: %q, %v", input, err)
		}
	}
	entries, err := os.ReadDir(out)
	if err != nil || len(entries) != 1 || entries[0].Name() != "H.full.png" {
		t.Fatalf("stale or missing artifacts: %v, %v", entries, err)
	}
	if err := runPhotoDemo(context.Background(), in, out, false, &report, stub, time.Second); !errors.Is(err, os.ErrExist) {
		t.Fatalf("existing directory did not fail: %v", err)
	}
}

func TestPhotoDemoPublicationRollsBackWithoutOverwrite(t *testing.T) {
	dir := t.TempDir()
	existing := filepath.Join(dir, "second.webp")
	if err := os.WriteFile(existing, []byte("old"), 0600); err != nil {
		t.Fatal(err)
	}
	err := publishPhotoJob(dir, []photoOutput{{Name: "first.jpg", body: []byte("first")}, {Name: "second.webp", body: []byte("second")}})
	if err == nil {
		t.Fatal("overwrote an old output")
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "second.webp" {
		t.Fatalf("failed rollback: %v, %v", entries, err)
	}
	data, err := os.ReadFile(existing)
	if err != nil || string(data) != "old" {
		t.Fatalf("old artifact changed: %q, %v", data, err)
	}
}
