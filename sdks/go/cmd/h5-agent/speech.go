package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"math/big"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/gorilla/websocket"
)

// A call-scoped, authenticated loopback relay. Only the dedicated VFS
// container sees the public certificate and the random per-call capability.
type speechBridge struct {
	dir, host, resources string
	voices               []string
	busy                 sync.Mutex
}
type speechInfo struct {
	Tools       capabilities
	workspace   *workspace
	Port        int
	Certificate []byte
	Token       string
	Voices      []string
}

func (b *speechBridge) acquire(ctx context.Context) (func(), error) {
	if !b.busy.TryLock() {
		return nil, errors.New("call in progress")
	}
	cleanup, err := b.start(ctx)
	if err != nil {
		b.busy.Unlock()
		return nil, err
	}
	return func() { cleanup(); b.busy.Unlock() }, nil
}

func (b *speechBridge) start(parent context.Context) (func(), error) {
	if b.host == "" {
		return nil, errors.New("ASR host required")
	}
	if err := os.MkdirAll(b.dir, 0700); err != nil {
		return nil, err
	}
	infoDir, err := os.Lstat(b.dir)
	if err != nil || !infoDir.IsDir() || infoDir.Mode().Perm()&0077 != 0 {
		return nil, errors.New("private speech directory required")
	}
	ctx, cancel := context.WithCancel(parent)
	var resources []func()
	stop := func() {
		cancel()
		for i := len(resources) - 1; i >= 0; i-- {
			resources[i]()
		}
	}
	ready := false
	defer func() {
		if !ready {
			stop()
		}
	}()
	root, err := os.MkdirTemp("/tmp", "btk-speech-")
	if err != nil {
		return nil, err
	}
	resources = append(resources, func() { os.RemoveAll(root) })
	tools := startWorkspace(ctx, b.resources)
	stream, post := filepath.Join(root, "a"), filepath.Join(root, "b")
	// Use private Unix sockets. No ASR or correction listener is exposed to the LAN.
	cmd := exec.CommandContext(ctx, "/usr/bin/ssh", "-T", "-N", "-o", "ForwardAgent=no", "-o", "BatchMode=yes", "-o", "StrictHostKeyChecking=yes",
		"-o", "ControlPath=none", "-o", "ConnectTimeout=6", "-o", "ExitOnForwardFailure=yes",
		"-o", "ServerAliveInterval=15", "-o", "ServerAliveCountMax=2",
		"-L", stream+":127.0.0.1:38002", "-L", post+":127.0.0.1:38130", "--", b.host)
	if err = cmd.Start(); err != nil {
		return nil, err
	}
	exited := make(chan struct{})
	go func() { cmd.Wait(); close(exited) }()
	resources = append(resources, func() { <-exited })
	deadline := time.NewTimer(7 * time.Second)
	defer deadline.Stop()
	for {
		_, e1 := os.Stat(stream)
		_, e2 := os.Stat(post)
		if e1 == nil && e2 == nil {
			break
		}
		select {
		case <-time.After(25 * time.Millisecond):
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-deadline.C:
			return nil, errors.New("speech link timeout")
		case <-exited:
			return nil, errors.New("speech link unavailable")
		}
	}
	listener, info, err := speechListener()
	if err != nil {
		return nil, err
	}
	info.Voices = b.voices
	info.Tools = tools.catalog(ctx)
	info.workspace = tools
	handler := speechHandler(info, stream, post)
	server := &http.Server{Handler: handler, ErrorLog: log.New(io.Discard, "", 0), ReadHeaderTimeout: 3 * time.Second, MaxHeaderBytes: 4096,
		IdleTimeout: 5 * time.Second, BaseContext: func(net.Listener) context.Context { return ctx }}
	resources = append(resources, func() { server.Close(); listener.Close() })
	go server.Serve(listener)
	f, err := os.CreateTemp(b.dir, ".call-")
	if err != nil {
		return nil, err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(info)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return nil, err
	}
	active := filepath.Join(b.dir, "active.json")
	if err = os.Rename(f.Name(), active); err != nil {
		return nil, err
	}
	resources = append(resources, func() { os.Remove(active) })
	ready = true
	return stop, nil
}

func speechListener() (net.Listener, speechInfo, error) {
	var info speechInfo
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, info, err
	}
	now := time.Now()
	// Each call pins a fresh certificate and destroys its listener on hangup.
	// Later streaming and correction requests make fresh TLS connections.
	tmpl := x509.Certificate{SerialNumber: big.NewInt(now.UnixNano()), DNSNames: []string{"host.docker.internal"},
		NotBefore: now.Add(-time.Minute), NotAfter: now.Add(7 * 24 * time.Hour),
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	cert, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, pub, key)
	if err != nil {
		return nil, info, err
	}
	var secret [32]byte
	if _, err = rand.Read(secret[:]); err != nil {
		return nil, info, err
	}
	listener, err := tls.Listen("tcp4", "127.0.0.1:0", &tls.Config{MinVersion: tls.VersionTLS13,
		Certificates: []tls.Certificate{{Certificate: [][]byte{cert}, PrivateKey: key}}})
	if err != nil {
		return nil, info, err
	}
	info.Port = listener.Addr().(*net.TCPAddr).Port
	info.Certificate, info.Token = cert, hex.EncodeToString(secret[:])
	return listener, info, nil
}

func speechHandler(info speechInfo, stream, post string) http.Handler {
	zip, correct := modelProxy(stream), modelProxy(post)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+info.Token)) != 1 ||
			r.Header.Get("Origin") != "" || r.URL.RequestURI() != r.URL.Path {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		r.Header.Del("Authorization")
		switch {
		case r.Method == "GET" && r.URL.Path == "/v1/audio/stream" && websocket.IsWebSocketUpgrade(r):
			zip.ServeHTTP(w, r)
		case r.Method == "POST" && r.URL.Path == "/v1/audio/transcriptions":
			r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
			correct.ServeHTTP(w, r)
		case r.Method == "POST" && r.URL.Path == "/v1/tools/call" && info.workspace != nil:
			info.workspace.invoke(w, r)
		case r.Method == "POST" && r.URL.Path == "/v1/audio/speech":
			var in struct{ Voice, Input string }
			if json.NewDecoder(http.MaxBytesReader(w, r.Body, 24<<10)).Decode(&in) != nil || !slices.Contains(info.Voices, in.Voice) || in.Input == "" {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			wav, err := systemVoice(r.Context(), in.Voice, in.Input)
			if err != nil {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
			w.Header().Set("Content-Type", "audio/wav")
			w.Write(wav)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	})
}

func modelProxy(socket string) *httputil.ReverseProxy {
	return &httputil.ReverseProxy{
		Rewrite:  func(p *httputil.ProxyRequest) { p.SetURL(&url.URL{Scheme: "http", Host: "127.0.0.1"}) },
		ErrorLog: log.New(io.Discard, "", 0),
		Transport: &http.Transport{DisableKeepAlives: true, DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{Timeout: 2 * time.Second}).DialContext(ctx, "unix", socket)
		}},
	}
}

func installedVoices(parent context.Context) []string {
	ctx, cancel := context.WithTimeout(parent, 3*time.Second)
	defer cancel()
	b, err := exec.CommandContext(ctx, "/usr/bin/say", "-v", "?").Output()
	if err != nil {
		return nil
	}
	return chineseVoices(string(b))
}

func chineseVoices(list string) []string {
	var out []string
	for _, line := range strings.Split(list, "\n") {
		f := strings.Fields(line)
		// say -v ? lists the locale before its example on macOS. Match
		// only approved voice names and a complete locale token.
		if len(f) >= 2 && (f[0] == "Tingting" && slices.Contains(f[1:], "zh_CN") ||
			f[0] == "Meijia" && slices.Contains(f[1:], "zh_TW")) && !slices.Contains(out, f[0]) {
			out = append(out, f[0])
		}
	}
	return out
}

// The system synthesizer writes a WAV, never the user's microphone input.
// Keep the prompt off argv, prevent device output and unlink the file after use.
func systemVoice(parent context.Context, voice, text string) ([]byte, error) {
	ctx, stop := context.WithTimeout(parent, 10*time.Second)
	defer stop()
	dir, err := os.MkdirTemp("", "btk-tts-")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "out.wav")
	cmd := exec.CommandContext(ctx, "/usr/bin/say", "-v", voice, "--file-format=WAVE", "--data-format=LEI16@24000", "-o", path, "-f", "-")
	// The answer is text, never Apple embedded speech commands ([[...]]).
	cmd.Stdin = strings.NewReader(strings.NewReplacer("[[", "［［", "]]", "］］").Replace(text))
	if err = cmd.Run(); err != nil {
		return nil, err
	}
	return os.ReadFile(path)
}
