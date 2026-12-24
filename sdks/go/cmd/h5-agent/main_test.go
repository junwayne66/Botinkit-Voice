package main

import (
	"bytes"
	"context"
	"encoding/pem"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	vfs "vfs.local/go"
)

func fixture(t *testing.T) *agent {
	t.Helper()
	a := &agent{root: t.TempDir(), host: host, key: "test-session"}
	for _, name := range assets {
		if err := os.WriteFile(filepath.Join(a.root, name), []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
	}
	return a
}

func TestAssetsAndOrigin(t *testing.T) {
	a := fixture(t)
	for path, name := range assets {
		r := httptest.NewRequest("GET", path, nil)
		r.RemoteAddr = "127.0.0.1:1234"
		r.Host = host
		w := httptest.NewRecorder()
		a.ServeHTTP(w, r)
		if w.Code != 200 || w.Body.String() != name || w.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Fatal(path)
		}
		if strings.HasSuffix(path, "js") && !strings.HasPrefix(w.Header().Get("Content-Type"), "text/javascript") {
			t.Fatal("MIME", path)
		}
		if path == "/" {
			c := w.Result().Cookies()
			if len(c) != 1 || !c[0].HttpOnly || c[0].SameSite != http.SameSiteStrictMode || c[0].Path != "/vfs" {
				t.Fatal("cookie scope")
			}
			if w.Header().Get("Permissions-Policy") != "microphone=(self)" {
				t.Fatal("microphone not allowed")
			}
			for _, part := range []string{"script-src 'self'", "worker-src 'self'", "ws://" + host} {
				if !strings.Contains(w.Header().Get("Content-Security-Policy"), part) {
					t.Fatal("CSP", part)
				}
			}
		}
	}
	if err := os.Remove(filepath.Join(a.root, "app.mjs")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(a.root, "index.html"), filepath.Join(a.root, "app.mjs")); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/app.mjs", "/index.html", "/other", "/../index.html", "/%61pp.mjs", "/?ticket=fake", "/vfs?", "/vfs?token=fake"} {
		r := httptest.NewRequest("GET", path, nil)
		r.RemoteAddr = "127.0.0.1:1234"
		r.Host = host
		w := httptest.NewRecorder()
		a.ServeHTTP(w, r)
		if w.Code != 403 && w.Code != 404 {
			t.Errorf("accepted %s", path)
		}
	}
}

func TestExternalNavigation(t *testing.T) {
	a := fixture(t)
	for _, tc := range []struct {
		path, mode, dest, origin string
		want                     int
	}{
		{"/", "navigate", "document", "", 200},
		{"/", "navigate", "iframe", "", 403},
		{"/", "cors", "empty", "", 403},
		{"/", "navigate", "document", "https://example.invalid", 403},
		{"/app.mjs", "navigate", "document", "", 403},
		{"/vfs", "navigate", "document", "", 403},
	} {
		r := httptest.NewRequest("GET", tc.path, nil)
		r.RemoteAddr = "127.0.0.1:1234"
		r.Host = host
		r.Header.Set("Sec-Fetch-Site", "cross-site")
		r.Header.Set("Sec-Fetch-Mode", tc.mode)
		r.Header.Set("Sec-Fetch-Dest", tc.dest)
		if tc.origin != "" {
			r.Header.Set("Origin", tc.origin)
		}
		w := httptest.NewRecorder()
		a.ServeHTTP(w, r)
		if w.Code != tc.want || (tc.want != 200 && len(w.Result().Cookies()) != 0) {
			t.Errorf("%+v got %d", tc, w.Code)
		}
	}
}

func TestWebSocketGate(t *testing.T) {
	a := fixture(t)
	for _, bad := range []string{"host", "peer", "origin", "missing-origin", "cookie", "invalid-cookie", "protocol", "cross-site", "method", "query"} {
		r := httptest.NewRequest("GET", "/vfs", nil)
		r.RemoteAddr = "127.0.0.1:1234"
		r.Host = host
		r.Header.Set("Origin", "http://"+host)
		r.AddCookie(&http.Cookie{Name: sessionCookie, Value: a.key})
		r.Header.Set("Sec-WebSocket-Protocol", protocol)
		switch bad {
		case "host":
			r.Host = "localhost:18968"
		case "peer":
			r.RemoteAddr = "192.0.2.1:4000"
		case "origin":
			r.Header.Set("Origin", "https://example.invalid")
		case "missing-origin":
			r.Header.Del("Origin")
		case "cookie":
			r.Header.Del("Cookie")
		case "invalid-cookie":
			r.Header.Set("Cookie", sessionCookie+"=wrong")
		case "protocol":
			r.Header.Set("Sec-WebSocket-Protocol", "vfs.v1, other")
		case "cross-site":
			r.Header.Set("Sec-Fetch-Site", "cross-site")
		case "method":
			r.Method = "OPTIONS"
		case "query":
			r.RequestURI += "?ticket=fake"
		}
		w := httptest.NewRecorder()
		a.ServeHTTP(w, r)
		if w.Code != 403 || w.Header().Get("Access-Control-Allow-Origin") != "" {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestRelayTLS(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	closed := make(chan struct{})
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(closed)
		if r.URL.Path != "/vfs" || r.Header.Get("Device-Id") != "fixture" || r.Header.Get("Authorization") != "Bearer test-ticket" || r.Header.Get("Cookie") != "" {
			t.Error("unexpected upstream authentication")
			w.WriteHeader(401)
			return
		}
		u := websocket.Upgrader{Subprotocols: []string{protocol}}
		c, err := u.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer c.Close()
		_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
		for {
			k, p, err := c.ReadMessage()
			if err != nil {
				return
			}
			if err := c.WriteMessage(k, p); err != nil {
				return
			}
		}
	}))
	defer up.Close()
	ca := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: up.Certificate().Raw})
	a := fixture(t)
	a.dial = func(ctx context.Context) (*websocket.Conn, error) {
		return vfs.DialRelay(ctx, "wss"+strings.TrimPrefix(up.URL, "https")+"/vfs", "fixture", []byte("test-ticket"), ca)
	}
	local := httptest.NewUnstartedServer(a)
	a.host = local.Listener.Addr().String()
	local.Start()
	defer local.Close()
	page, err := local.Client().Get(local.URL + "/")
	if err != nil {
		t.Fatal(err)
	}
	page.Body.Close()
	if len(page.Cookies()) != 1 {
		t.Fatal("missing session")
	}
	d := websocket.Dialer{Subprotocols: []string{protocol}, HandshakeTimeout: time.Second}
	h := http.Header{}
	h.Set("Origin", local.URL)
	h.Set("Cookie", page.Cookies()[0].String())
	c, _, err := d.Dial("ws://"+a.host+"/vfs", h)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if c.Subprotocol() != protocol {
		t.Fatal("missing subprotocol")
	}
	_ = c.SetReadDeadline(time.Now().Add(3 * time.Second))
	for kind, msg := range map[int][]byte{websocket.TextMessage: []byte(`{"type":"conversation.start"}`), websocket.BinaryMessage: bytes.Repeat([]byte{0x00, 0xff}, 328)} {
		if err := c.WriteMessage(kind, msg); err != nil {
			t.Fatal(err)
		}
		k, p, err := c.ReadMessage()
		if err != nil || kind != k || !bytes.Equal(p, msg) {
			t.Fatalf("relay: %v", err)
		}
	}
	files, err := os.ReadDir(tmp)
	if err != nil || len(files) != 0 {
		t.Fatal("temporary credential artifacts remain")
	}
	c.Close()
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("upstream not closed")
	}
	a.active.Wait()
}

func TestEnrollmentErrorSanitized(t *testing.T) {
	a := fixture(t)
	a.dial = func(context.Context) (*websocket.Conn, error) { return nil, errors.New("unfiltered private details") }
	s := httptest.NewUnstartedServer(a)
	a.host = s.Listener.Addr().String()
	s.Start()
	defer s.Close()
	d := websocket.Dialer{Subprotocols: []string{protocol}, HandshakeTimeout: time.Second}
	h := http.Header{}
	h.Set("Origin", s.URL)
	h.Set("Cookie", sessionCookie+"="+a.key)
	c, _, err := d.Dial("ws://"+a.host+"/vfs", h)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = c.SetReadDeadline(time.Now().Add(time.Second))
	_, _, err = c.ReadMessage()
	if !websocket.IsCloseError(err, 1011) || strings.Contains(err.Error(), "private") {
		t.Fatal("unsafe close")
	}
}

func TestHangupWhileDialing(t *testing.T) {
	a := fixture(t)
	started, canceled, release := make(chan struct{}), make(chan struct{}), make(chan struct{})
	a.dial = func(ctx context.Context) (*websocket.Conn, error) {
		close(started)
		select {
		case <-ctx.Done():
			close(canceled)
		case <-release:
		}
		return nil, context.Canceled
	}
	s := httptest.NewUnstartedServer(a)
	a.host = s.Listener.Addr().String()
	s.Start()
	defer s.Close()
	defer close(release)
	d := websocket.Dialer{Subprotocols: []string{protocol}, HandshakeTimeout: time.Second}
	h := http.Header{}
	h.Set("Origin", s.URL)
	h.Set("Cookie", sessionCookie+"="+a.key)
	c, _, err := d.Dial("ws://"+a.host+"/vfs", h)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	<-started
	if err := c.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(1000, ""), time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("upstream dial survived the browser hangup")
	}
	a.active.Wait()
}

func TestComposeEnrollmentConfiguration(t *testing.T) {
	t.Setenv("VFS_SSH_HOST", "")
	t.Setenv("VFS_COMPOSE_DIR", "")
	if _, _, err := composeEnrollment(true); err == nil {
		t.Fatal("missing deployment must not select a host")
	}
	t.Setenv("VFS_SSH_HOST", "voice-test")
	t.Setenv("VFS_COMPOSE_DIR", "/srv/voice team's service")
	host, command, err := composeEnrollment(false)
	if err != nil || host != "voice-test" || strings.Contains(command, "app.ticket") || !strings.Contains(command, "cat /tmp/vfs.crt") || !strings.Contains(command, `'/srv/voice team'\''s service'`) {
		t.Fatal("unexpected readiness command")
	}
	if _, command, err := composeEnrollment(true); err != nil || strings.Count(command, "app.ticket "+webDevice) != 1 {
		t.Fatal("missing device-bound ticket")
	}
	t.Setenv("VFS_SSH_HOST", "-invalid")
	if _, _, err := composeEnrollment(true); err == nil {
		t.Fatal("option used as an alias")
	}
}
