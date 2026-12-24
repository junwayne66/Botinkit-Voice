package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"time"

	vfs "vfs.local/go"
)

func main() {
	input := flag.String("in", "", "16 kHz mono PCM16 WAV")
	output := flag.String("out", "", "24 kHz mono PCM16 WAV")
	pipe := flag.Bool("pipe", false, "stdin 16 kHz / stdout 24 kHz, mono raw PCM16LE")
	timeout := flag.Duration("timeout", 2*time.Minute, "smoke call deadline")
	flag.Parse()
	if flag.NArg() != 0 || (*pipe && (*input != "" || *output != "")) || (!*pipe && (*input == "" || *output == "" || *input == *output || *timeout <= 0)) {
		flag.Usage()
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var err error
	if *pipe {
		err = stream(ctx)
	} else {
		ctx, cancel := context.WithTimeout(ctx, *timeout)
		defer cancel()
		err = smoke(ctx, *input, *output)
	}
	if err == nil || errors.Is(err, context.Canceled) && *pipe {
		return
	}
	var fs *os.PathError
	if errors.As(err, &fs) {
		err = errors.New("audio file or pipe I/O failed")
	}
	fmt.Fprintln(os.Stderr, "vfs:", err)
	os.Exit(1)
}

func smoke(ctx context.Context, src, dst string) error {
	f, err := os.Open(src)
	if err != nil {
		return err
	}
	defer f.Close()
	srcInfo, err := f.Stat()
	if err != nil {
		return err
	}
	if dstInfo, err := os.Stat(dst); err == nil {
		if os.SameFile(srcInfo, dstInfo) {
			return errors.New("input and output must refer to different files")
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	out, err := os.CreateTemp(filepath.Dir(dst), ".vfs-*.wav")
	if err != nil {
		return err
	}
	defer os.Remove(out.Name())
	if err = vfs.Smoke(ctx, vfs.FromEnv(), f, out); err != nil {
		out.Close()
		return err
	}
	if err = out.Close(); err != nil {
		return err
	}
	return os.Rename(out.Name(), dst)
}

type packet struct {
	generation uint64
	data       []byte
}
type sink struct {
	q          chan packet
	generation atomic.Uint64
}

func (s *sink) Stop() {
	s.generation.Add(1)
	// The call loop serializes Stop and WritePCM. Drop queued samples now,
	// even if the pipe consumer is blocked on a previous write.
	for {
		select {
		case <-s.q:
		default:
			return
		}
	}
}
func (s *sink) WritePCM(b []byte) error {
	select {
	case s.q <- packet{s.generation.Load(), b}:
		return nil
	default:
		return errors.New("output pipe stalled")
	}
}

func (s *sink) play(ctx context.Context) error {
	// A closed playback pipe must reach the call loop as EPIPE so it can hang up.
	brokenPipe := make(chan os.Signal, 1)
	signal.Notify(brokenPipe, syscall.SIGPIPE)
	defer signal.Stop(brokenPipe)
	for {
		select {
		case <-ctx.Done():
			return nil
		case p := <-s.q:
			if p.generation != s.generation.Load() {
				continue
			}
			if _, err := os.Stdout.Write(p.data); err != nil {
				return err
			}
		}
	}
}

func stream(ctx context.Context) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	output := &sink{q: make(chan packet, 50)}
	commands := make(chan vfs.Command, 8)
	signals := make(chan os.Signal, 8)
	signal.Notify(signals, syscall.SIGUSR1, syscall.SIGUSR2)
	defer signal.Stop(signals)
	go func() {
		muted := false
		for {
			select {
			case <-ctx.Done():
				return
			case sig := <-signals:
				command := vfs.Interrupt
				if sig == syscall.SIGUSR1 {
					muted = !muted
					command = vfs.Mute
					if !muted {
						command = vfs.Unmute
					}
				}
				select {
				case <-ctx.Done():
					return
				case commands <- command:
				}
			}
		}
	}()
	writeFailed := make(chan error, 1)
	go func() {
		if err := output.play(ctx); err != nil {
			writeFailed <- err
			cancel()
		}
	}()
	err := vfs.Call(ctx, vfs.FromEnv(), os.Stdin, output, commands)
	select {
	case e := <-writeFailed:
		return e
	default:
	}
	if errors.Is(err, io.EOF) {
		return nil
	}
	return err
}
