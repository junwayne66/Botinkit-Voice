// h5-agent serves the shared H5 files and enrolls one upstream per local WebSocket.
package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/gorilla/websocket"
	vfs "vfs.local/go"
)

const (
	host          = "127.0.0.1:18968"
	sessionCookie = "vfs_h5"
	protocol      = "vfs.v1"
)

var assets = map[string]string{
	"/": "index.html", "/app.mjs": "app.mjs", "/style.css": "style.css",
	"/people.mjs": "people.mjs", "/mac-media.mjs": "mac-media.mjs", "/audio-worklet.js": "audio-worklet.js", "/media.mjs": "media.mjs", "/protocol.mjs": "protocol.mjs",
	"/tasks.mjs": "tasks.mjs", "/board.mjs": "board.mjs", "/subtitles.mjs": "subtitles.mjs", "/readiness.mjs": "readiness.mjs",
}

type agent struct {
	root, host, key string
	voices          []string
	setup           func(context.Context) (func(), error)
	dial            func(context.Context) (*websocket.Conn, error)
	readiness       readiness
	active          sync.WaitGroup
}

func main() {
	root := flag.String("root", "web/app", "directory containing the shared H5 files")
	asrHost := flag.String("asr-host", os.Getenv("VOICE_ASR_HOST"), "configured SSH alias for the desktop ASR endpoints")
	desktop := flag.Bool("mac-docker", false, "use the Mac desktop container and exit on parent pipe EOF")
	profiles := flag.Bool("mac-voiceprints", false, "handle one private native voice profile request via stdin")
	meetings := flag.Bool("mac-meetings", false, "handle one private discussion history request via stdin")
	tasks := flag.Bool("mac-tasks", false, "manage desktop tasks over the private native pipe")
	flag.Parse()
	if *profiles || *meetings || *tasks {
		d := dockerHost{addr: "127.0.0.1:38112", run: dockerVFS}
		channel := "voiceprints"
		if *meetings {
			channel = "meetings"
		} else if *tasks {
			channel = "tasks"
		}
		if d.manage(context.Background(), os.Stdin, os.Stdout, channel) != nil {
			os.Exit(1)
		}
		return
	}
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		os.Exit(1)
	}
	a := &agent{root: *root, host: host, key: hex.EncodeToString(secret[:]), dial: enroll}
	a.readiness.discover = discoverReady
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if *desktop {
		d := dockerHost{addr: "127.0.0.1:38112", run: dockerVFS}
		base, err := os.UserConfigDir()
		if err != nil {
			os.Exit(1)
		}
		a.voices = append([]string{"alloy"}, installedVoices(ctx)...)
		relay := &speechBridge{resources: filepath.Join(filepath.Dir(*root), "workspace"), dir: filepath.Join(base, "Botinkit-Voice", "link"), host: *asrHost, voices: a.voices[1:]}
		a.setup, a.dial = relay.acquire, d.dial
		a.readiness.discover = d.discover
		a.host = "127.0.0.1:0"
	}
	ln, err := net.Listen("tcp4", a.host)
	if err != nil {
		fmt.Fprintln(os.Stderr, "h5-agent: local listener unavailable")
		os.Exit(1)
	}
	a.host = ln.Addr().String()
	if *desktop {
		// Single startup message. EOF delimits it, while stdin stays open for
		// the lifetime of the Mac window. Enrollment uses separate pipes.
		fmt.Println("http://" + a.host + "/")
		_ = os.Stdout.Close()
		go func() { _, _ = io.Copy(io.Discard, os.Stdin); stop() }()
	}
	srv := &http.Server{Addr: a.host, Handler: a, ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 10 * time.Second,
		MaxHeaderBytes: 16384, ErrorLog: log.New(io.Discard, "", 0), BaseContext: func(net.Listener) context.Context { return ctx }}
	done := make(chan struct{})
	go func() {
		<-ctx.Done()
		_ = srv.Shutdown(context.Background())
		// HTTP shutdown does not wait for hijacked WebSockets or enrollment cleanup.
		a.active.Wait()
		close(done)
	}()
	if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		fmt.Fprintln(os.Stderr, "h5-agent: local listener failed")
		os.Exit(1)
	}
	<-done
}

func (a *agent) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("X-Frame-Options", "DENY")
	h.Set("Cross-Origin-Resource-Policy", "same-origin")
	h.Set("Referrer-Policy", "no-referrer")
	h.Set("Permissions-Policy", "microphone=(self)")
	h.Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; worker-src 'self'; connect-src 'self' ws://"+a.host+"; object-src 'none'; frame-ancestors 'none'; base-uri 'none'")
	peer, _, err := net.SplitHostPort(r.RemoteAddr)
	origins := r.Header.Values("Origin")
	site := r.Header.Get("Sec-Fetch-Site")
	// Opening a link from another app must not grant cross-site access to assets or calls.
	landing := r.URL.Path == "/" && len(origins) == 0 &&
		r.Header.Get("Sec-Fetch-Mode") == "navigate" && r.Header.Get("Sec-Fetch-Dest") == "document"
	if err != nil || peer != "127.0.0.1" || r.Host != a.host || r.Method != http.MethodGet ||
		r.RequestURI != r.URL.Path || (!landing && site != "" && site != "none" && site != "same-origin") ||
		len(origins) > 1 || (len(origins) == 1 && origins[0] != "http://"+a.host) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	if r.URL.Path == "/ready" {
		a.readiness.ServeHTTP(w, r)
		return
	}
	if r.URL.Path == "/vfs" || r.URL.Path == "/vfs/voices" && a.voices != nil {
		cookie, err := r.Cookie(sessionCookie)
		if err != nil || subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(a.key)) != 1 {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.URL.Path == "/vfs/voices" {
			h.Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(a.voices)
			return
		}
		protos := r.Header.Values("Sec-WebSocket-Protocol")
		if len(origins) != 1 || len(protos) != 1 || protos[0] != protocol {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		a.relay(w, r)
		return
	}
	name, ok := assets[r.URL.Path]
	if !ok {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	path := filepath.Join(a.root, name)
	info, err := os.Lstat(path)
	if err != nil || !info.Mode().IsRegular() {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	data, err := os.ReadFile(path)
	if err != nil {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	switch name {
	case "index.html":
		http.SetCookie(w, &http.Cookie{Name: sessionCookie, Value: a.key, Path: "/vfs", HttpOnly: true, SameSite: http.SameSiteStrictMode})
		h.Set("Content-Type", "text/html; charset=utf-8")
	case "style.css":
		h.Set("Content-Type", "text/css; charset=utf-8")
	default:
		h.Set("Content-Type", "text/javascript; charset=utf-8")
	}
	_, _ = w.Write(data)
}

func (a *agent) relay(w http.ResponseWriter, r *http.Request) {
	a.active.Add(1)
	defer a.active.Done()
	upgrade := websocket.Upgrader{Subprotocols: []string{protocol}, HandshakeTimeout: 3 * time.Second}
	client, err := upgrade.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer client.Close()
	client.SetReadLimit(4096)
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	ready := make(chan *websocket.Conn, 1)
	done := make(chan int, 2)
	forward := func(dst, src *websocket.Conn) {
		for {
			kind, data, err := src.ReadMessage()
			if err != nil {
				if websocket.IsCloseError(err, websocket.CloseNormalClosure, websocket.CloseGoingAway) {
					done <- 1000
				} else if src != client && websocket.IsCloseError(err, websocket.CloseTryAgainLater) {
					done <- websocket.CloseTryAgainLater
				} else {
					done <- 1011
				}
				return
			}
			if dst == nil {
				select {
				case dst = <-ready:
				case <-ctx.Done():
					return
				}
			}
			_ = dst.SetWriteDeadline(time.Now().Add(time.Second))
			if dst.WriteMessage(kind, data) != nil {
				done <- 1011
				return
			}
		}
	}
	// After HTTP hijacking only a WebSocket read observes the browser closing.
	// Start that same reader before enrollment, not after session.created is available.
	go func() {
		defer cancel()
		forward(nil, client)
	}()
	if a.setup != nil {
		cleanup, e := a.setup(ctx)
		if e != nil {
			_ = client.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(1011, "audio service unavailable"), time.Now().Add(time.Second))
			return
		}
		defer cleanup()
	}
	up, err := a.dial(ctx)
	if err != nil {
		if ctx.Err() == nil {
			_ = client.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(1011, "upstream unavailable"), time.Now().Add(time.Second))
		}
		return
	}
	defer up.Close()
	ready <- up
	go forward(client, up)
	code := websocket.CloseGoingAway
	select {
	case code = <-done:
	case <-r.Context().Done():
	}
	deadline := time.Now().Add(150 * time.Millisecond)
	for _, conn := range []*websocket.Conn{client, up} {
		_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(code, ""), deadline)
	}
}

func enroll(ctx context.Context) (*websocket.Conn, error) {
	enrollment, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	addr, data, err := composeMetadata(enrollment, true)
	if err != nil {
		return nil, err
	}
	ticket, cert, ok := bytes.Cut(data, []byte("\n"))
	if !ok || !bytes.HasPrefix(cert, []byte("-----BEGIN CERTIFICATE-----")) {
		return nil, errors.New("invalid enrollment")
	}
	return vfs.DialRelay(ctx, "wss://"+addr+"/vfs", webDevice, ticket, cert)
}

// Only a call requests a ticket. Readiness fetches just the address and public certificate.
const webDevice = "web-client"

func composeEnrollment(withTicket bool) (string, string, error) {
	host := os.Getenv("VFS_SSH_HOST")
	dir := os.Getenv("VFS_COMPOSE_DIR")
	if host == "" || strings.HasPrefix(host, "-") || strings.ContainsAny(host, " \t\r\n") || !strings.HasPrefix(dir, "/") {
		return "", "", errors.New("set VFS_SSH_HOST and an absolute VFS_COMPOSE_DIR")
	}
	// SSH passes a single command to the remote shell. Keep the directory one literal argument.
	script := "set -e\ncd '" + strings.ReplaceAll(dir, "'", "'\\''") + "'\n" +
		"set -- $SSH_CONNECTION; echo \"$3\"\n"
	if withTicket {
		script += "docker compose exec -T vfs python -B -m app.ticket " + webDevice + "\n"
	}
	return host, script + "docker compose exec -T vfs cat /tmp/vfs.crt", nil
}

func composeMetadata(ctx context.Context, withTicket bool) (string, []byte, error) {
	host, script, err := composeEnrollment(withTicket)
	if err != nil {
		return "", nil, err
	}
	cmd := exec.CommandContext(ctx, "ssh", "-o", "ClearAllForwardings=yes", "-o", "StrictHostKeyChecking=yes",
		"-o", "BatchMode=yes", "-o", "ConnectTimeout=8", "--", host, script)
	cmd.Stderr = io.Discard
	buf, err := cmd.Output()
	if err != nil {
		return "", nil, errors.New("enrollment unavailable")
	}
	raw, data, ok := bytes.Cut(buf, []byte("\n"))
	ip, err := netip.ParseAddr(string(raw))
	if !ok || err != nil || !ip.Is4() || !ip.IsPrivate() {
		return "", nil, errors.New("invalid enrollment host")
	}
	return net.JoinHostPort(ip.String(), "38102"), data, nil
}
