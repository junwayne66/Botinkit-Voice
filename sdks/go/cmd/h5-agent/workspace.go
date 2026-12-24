package main

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"time"
)

type capabilities struct {
	Names []string          `json:"names"`
	Files []string          `json:"files"`
	Pages map[string]string `json:"pages"`
}

type invocation struct {
	ctx   context.Context
	body  []byte
	reply chan []byte
}

type workspace struct {
	ready chan capabilities
	calls chan invocation
	done  chan struct{}
}

// Serialise stdio, including the response to an abandoned HTTP request.
// A late result must never become the next tool's evidence.
func startWorkspace(ctx context.Context, root string) *workspace {
	w := &workspace{make(chan capabilities, 1), make(chan invocation), make(chan struct{})}
	go w.run(ctx, root)
	return w
}

func (w *workspace) run(ctx context.Context, root string) {
	defer close(w.done)
	var runtime struct{ Node string }
	raw, err := os.ReadFile(filepath.Join(root, "runtime.json"))
	if err != nil || json.Unmarshal(raw, &runtime) != nil || !filepath.IsAbs(runtime.Node) {
		return
	}
	cmd := exec.CommandContext(ctx, runtime.Node, filepath.Join(root, "tools.cjs"))
	cmd.Env = []string{"PATH=/usr/bin:/bin", "TMPDIR=" + os.TempDir(), "HOME=" + os.TempDir(), "LANG=en_US.UTF-8"}
	in, err := cmd.StdinPipe()
	if err != nil {
		return
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return
	}
	cmd.Cancel = func() error { return in.Close() }
	cmd.WaitDelay = 2 * time.Second
	if cmd.Start() != nil {
		return
	}
	defer cmd.Wait()
	defer in.Close()
	scan := bufio.NewScanner(out)
	var caps capabilities
	if !scan.Scan() || json.Unmarshal(scan.Bytes(), &caps) != nil {
		return
	}
	w.ready <- caps
	for {
		select {
		case <-ctx.Done():
			return
		case q := <-w.calls:
			if q.ctx.Err() != nil {
				continue
			}
			if _, err = in.Write(append(q.body, '\n')); err != nil || !scan.Scan() {
				return
			}
			q.reply <- []byte(scan.Text())
		}
	}
}

func (w *workspace) catalog(ctx context.Context) capabilities {
	select {
	case caps := <-w.ready:
		return caps
	case <-ctx.Done():
	case <-w.done:
	case <-time.After(2 * time.Second):
	}
	return capabilities{}
}

func (w *workspace) invoke(dst http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(http.MaxBytesReader(dst, r.Body, 4096))
	if err != nil || !json.Valid(body) {
		dst.WriteHeader(http.StatusBadRequest)
		return
	}
	// Canonicalise to one physical line. Never accept an extra stdio request.
	var input struct {
		Name string          `json:"name"`
		Args json.RawMessage `json:"args"`
	}
	if json.Unmarshal(body, &input) != nil || input.Name == "" {
		dst.WriteHeader(http.StatusBadRequest)
		return
	}
	body, _ = json.Marshal(input)
	timeout := 12 * time.Second
	if input.Name == "browser_navigate" || input.Name == "browser_search" {
		timeout = 15 * time.Second
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	call := invocation{ctx, body, make(chan []byte, 1)}
	select {
	case w.calls <- call:
		select {
		case b := <-call.reply:
			dst.Header().Set("Content-Type", "application/json")
			_, _ = dst.Write(b)
			return
		case <-w.done:
		case <-ctx.Done():
		}
	case <-w.done:
	case <-ctx.Done():
	}
	dst.WriteHeader(http.StatusServiceUnavailable)
}
