package server

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"vfs.local/server/app/voiceprint"

	"github.com/gorilla/websocket"
	"vfs.local/server/app/model"
)

type localOnly struct{ model.Provider }

func (localOnly) BeforeCall(context.Context) error { panic("readiness must not probe upstream") }

type unavailable struct{ localOnly }

func (unavailable) Status() (bool, any) { return false, map[string]string{"state": "offline"} }

func request(h http.Handler, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, "https://vfs.invalid"+path, nil)
	r.RemoteAddr = "127.0.0.1:9876"
	h.ServeHTTP(rec, r)
	return rec
}

func TestHealthAndReadyAreLocal(t *testing.T) {
	for _, tc := range []struct {
		path     string
		provider model.Provider
		code     int
		state    string
	}{
		{"/health", unavailable{}, 200, ""},
		{"/ready", unavailable{}, 503, "offline"},
		{"/ready", localOnly{}, 200, "unknown"},
	} {
		h := New([]string{"127.0.0.1"}, t.TempDir(), tc.provider)
		rec := request(h, tc.path)
		var msg struct {
			Version string
			Calls   *int
			Model   struct{ State string }
		}
		if rec.Code != tc.code || json.Unmarshal(rec.Body.Bytes(), &msg) != nil || msg.Version != "vfs-go-1" || msg.Calls == nil || *msg.Calls != 0 || msg.Model.State != tc.state {
			t.Errorf("%s: %d %s", tc.path, rec.Code, rec.Body.String())
		}
	}
}

func TestAdmissionUsesPeerTLSAndExactRoutes(t *testing.T) {
	h := New([]string{"127.0.0.1"}, t.TempDir(), localOnly{})
	for _, tc := range []struct {
		method, url, remote string
		code                int
	}{
		{"GET", "https://vfs.invalid/health", "127.0.0.2:8765", 403},
		{"GET", "https://vfs.invalid/ready", "malformed", 403},
		{"GET", "http://vfs.invalid/vfs", "127.0.0.1:8765", 403},
		{"POST", "https://vfs.invalid/health", "127.0.0.1:8765", 405},
		{"GET", "https://vfs.invalid/vfs?ticket=ignored", "127.0.0.1:8765", 404},
		{"GET", "https://vfs.invalid/%76fs", "127.0.0.1:8765", 404},
		{"GET", "https://vfs.invalid/ready?", "127.0.0.1:8765", 404},
		{"GET", "https://vfs.invalid/other", "127.0.0.1:8765", 404},
		{"GET", "https://vfs.invalid/vfs", "127.0.0.1:8765", 400},
	} {
		r := httptest.NewRequest(tc.method, tc.url, nil)
		r.RemoteAddr = tc.remote
		r.Header.Set("X-Forwarded-For", "127.0.0.1")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != tc.code {
			t.Errorf("expected %d for %s, got %d", tc.code, tc.url, rec.Code)
		}
	}
}

func TestMalformedHeadersDoNotRedeemTicket(t *testing.T) {
	dir := ticketFixtureDir(t)
	h := New([]string{"127.0.0.1"}, dir, localOnly{})
	token := issued(t, "demo", dir)
	for _, tc := range []struct {
		name, value string
		code        int
	}{
		{"Sec-WebSocket-Protocol", "vfs.v1", 400},
		{"Origin", "https://app.example.invalid", 403},
		{"Origin", "https://vfs.invalid", 403},
		{"Device-Id", "demo", 401},
		{"Authorization", "Bearer " + token, 401},
	} {
		r := httptest.NewRequest(http.MethodGet, "https://vfs.invalid/vfs", nil)
		r.RemoteAddr = "127.0.0.1:4000"
		r.Header.Set("Connection", "Upgrade")
		r.Header.Set("Upgrade", "websocket")
		r.Header.Set("Sec-WebSocket-Protocol", "vfs.v1")
		r.Header.Set("Device-Id", "demo")
		r.Header.Set("Authorization", "Bearer "+token)
		r.Header.Add(tc.name, tc.value)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != tc.code {
			t.Errorf("unexpected %s returned %d", tc.name, rec.Code)
		}
	}
	if !redeem("demo", token, dir) {
		t.Fatal("malformed headers consumed a ticket")
	}
}

func TestWSSSessionAndSingleUse(t *testing.T) {
	dir := ticketFixtureDir(t)
	h := New([]string{"127.0.0.1"}, dir, localOnly{})
	pair, err := Certificate("127.0.0.1", dir)
	if err != nil {
		t.Fatal(err)
	}
	ts := httptest.NewUnstartedServer(h)
	ts.TLS = &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{pair}}
	ts.StartTLS()
	defer ts.Close()
	dialer := websocket.Dialer{
		HandshakeTimeout: 3 * time.Second,
		TLSClientConfig:  ts.Client().Transport.(*http.Transport).TLSClientConfig.Clone(),
	}
	url := "wss" + strings.TrimPrefix(ts.URL, "https") + "/vfs"
	token := issued(t, "demo", dir)
	dial := func(device string, protocols []string, expected int) *websocket.Conn {
		t.Helper()
		dialer.Subprotocols = protocols
		headers := http.Header{}
		headers.Set("Device-Id", device)
		headers.Set("Authorization", "Bearer "+token)
		conn, res, err := dialer.Dial(url, headers)
		if res != nil {
			defer res.Body.Close()
		}
		if res == nil || res.StatusCode != expected || (err == nil) != (expected == 101) {
			if conn != nil {
				conn.Close()
			}
			t.Fatalf("expected status %d, upgrade error %v", expected, err)
		}
		return conn
	}
	proto := []string{"vfs.v1"}
	dial("demo", nil, 400)
	dial("demo", []string{"vfs.v1", "other"}, 400)
	dial("other", proto, 401)
	conn := dial("demo", proto, 101)
	defer conn.Close()
	if conn.Subprotocol() != "vfs.v1" {
		t.Fatal("wrong subprotocol")
	}
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	var first struct{ Type string }
	if err := conn.ReadJSON(&first); err != nil || first.Type != "session.created" {
		t.Fatalf("initial session event %s, %v", first.Type, err)
	}
	dial("demo", proto, 401)
	calls := func() int {
		t.Helper()
		var msg struct{ Calls *int }
		res := request(h, "/health")
		if json.Unmarshal(res.Body.Bytes(), &msg) != nil || msg.Calls == nil {
			t.Fatal("invalid call count")
		}
		return *msg.Calls
	}
	if calls() != 1 {
		t.Fatal("active session missing")
	}
	if err := conn.WriteMessage(websocket.TextMessage, make([]byte, 4097)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := conn.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseMessageTooBig) {
		t.Fatalf("oversized message: %v", err)
	}
	deadline := time.Now().Add(2 * time.Second)
	for calls() != 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if calls() != 0 {
		t.Fatal("call count did not return to zero")
	}
}

func TestMaxSessionMatchesDesktopAdmission(t *testing.T) {
	dir := ticketFixtureDir(t)
	registry, err := voiceprint.Open(filepath.Join(t.TempDir(), "test.box"), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		device  string
		desktop bool
		limit   float64
	}{
		{"mac-desktop", true, 0}, {"other", true, 3600}, {"mac-desktop", false, 3600},
	} {
		h := New([]string{"127.0.0.1"}, dir, localOnly{})
		if tc.desktop {
			h = NewDesktop([]string{"127.0.0.1"}, dir, localOnly{}, nil, registry, nil, nil)
		}
		ts := httptest.NewTLSServer(h)
		dialer := websocket.Dialer{Subprotocols: []string{protocol}, TLSClientConfig: ts.Client().Transport.(*http.Transport).TLSClientConfig.Clone()}
		headers := http.Header{"Device-Id": {tc.device}, "Authorization": {"Bearer " + issued(t, tc.device, dir)}}
		c, _, err := dialer.Dial("wss"+strings.TrimPrefix(ts.URL, "https")+"/vfs", headers)
		if err != nil {
			ts.Close()
			t.Fatal(err)
		}
		c.SetReadDeadline(time.Now().Add(3 * time.Second))
		var hello struct{ Capabilities map[string]any }
		err = c.ReadJSON(&hello)
		c.Close()
		ts.Close()
		limit, present := hello.Capabilities["max_session_s"]
		if err != nil || tc.limit == 0 && present || tc.limit != 0 && limit != tc.limit {
			t.Errorf("desktop=%t device=%s max=%v err=%v", tc.desktop, tc.device, limit, err)
		}
	}
}
