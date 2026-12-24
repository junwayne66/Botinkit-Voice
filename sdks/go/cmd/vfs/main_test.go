package main

import (
	"context"
	"errors"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestRejectAliasedWAV(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "original.wav")
	if err := os.WriteFile(src, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "copy.wav")
	if err := os.Link(src, link); err != nil {
		t.Fatal(err)
	}
	for _, dst := range []string{dir + "/./original.wav", link} {
		err := smoke(context.Background(), src, dst)
		if err == nil || !strings.Contains(err.Error(), "different files") {
			t.Fatalf("expected alias rejection before reading WAV, got %v", err)
		}
	}
}

func TestPipeStopFreesBackpressuredQueue(t *testing.T) {
	s := &sink{q: make(chan packet, 50)}
	for i := 0; i < cap(s.q); i++ {
		if err := s.WritePCM([]byte{1, 0}); err != nil {
			t.Fatal(err)
		}
	}
	s.Stop()
	if err := s.WritePCM([]byte{2, 0}); err != nil {
		t.Fatal("queue still full after stop")
	}
	next := <-s.q
	if next.data[0] != 2 || next.generation != s.generation.Load() {
		t.Fatal("stale queued output")
	}
}

func TestVFSPipeBrokenOutput(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	r.Close()
	cmd := vfsHostProcess(t, ctx, "broken-output")
	cmd.Stdout = w
	if err := cmd.Run(); err != nil {
		t.Fatalf("stdout write must return EPIPE to the host: %v", err)
	}
}

func vfsHostProcess(t *testing.T, ctx context.Context, mode string, args ...string) *exec.Cmd {
	t.Helper()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, bin, append([]string{"-test.run=^TestVFSHostProcess$", "--"}, args...)...)
	cmd.Env = []string{"VFS_TEST_HOST=" + mode}
	return cmd
}

func TestVFSHostProcess(t *testing.T) {
	switch os.Getenv("VFS_TEST_HOST") {
	case "cli":
		flag.CommandLine = flag.NewFlagSet("vfs", flag.ExitOnError)
		os.Args = append(os.Args[:1], os.Args[3:]...)
		main()
		os.Exit(0)
	case "broken-output":
		out := &sink{q: make(chan packet, 1)}
		if err := out.WritePCM([]byte{1, 0}); err != nil {
			t.Fatal(err)
		}
		if err := out.play(context.Background()); !errors.Is(err, syscall.EPIPE) {
			t.Fatalf("write error = %v, want EPIPE", err)
		}
		os.Exit(0)
	}
}
