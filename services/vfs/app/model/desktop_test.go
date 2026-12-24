package model

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/x509"
	"encoding/json"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestDesktopLinkIsFrozenPerCall(t *testing.T) {
	cert := func(host string) []byte {
		pub, key, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		leaf := &x509.Certificate{SerialNumber: big.NewInt(1), DNSNames: []string{host}, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Minute)}
		b, err := x509.CreateCertificate(rand.Reader, leaf, leaf, pub, key)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	f := filepath.Join(t.TempDir(), "active.json")
	d := (&Client{}).WithDesktop(f).(*desktopHost)
	if _, err := d.ForCall(); err == nil {
		t.Fatal("missing link")
	}
	save := func(host, token string, voices []string) {
		data, err := json.Marshal(map[string]any{"Certificate": cert(host), "Token": token, "Port": 54321, "Voices": voices})
		if err != nil || os.WriteFile(f, data, 0600) != nil {
			t.Fatal("fixture")
		}
	}
	token := strings.Repeat("c", 64)
	save("host.docker.internal", "", nil)
	if _, err := d.ForCall(); err == nil {
		t.Fatal("missing authorization")
	}
	save("invalid.example", token, nil)
	if _, err := d.ForCall(); err == nil {
		t.Fatal("wrong certificate")
	}
	save("host.docker.internal", token, []string{"Tingting", "unknown"})
	p, err := d.ForCall()
	if err != nil {
		t.Fatal(err)
	}
	first := p.(*desktopCall)
	save("host.docker.internal", strings.Repeat("e", 64), []string{"Meijia"})
	q, err := d.ForCall()
	if err != nil {
		t.Fatal(err)
	}
	second := q.(*desktopCall)
	if !slices.Equal(first.DesktopVoices(), []string{"alloy", "Tingting"}) || !slices.Equal(second.DesktopVoices(), []string{"alloy", "Meijia"}) || first.link.token == second.link.token {
		t.Fatal("cross-call capability leak")
	}
	if first.CaptionASR().desktop != first.link {
		t.Fatal("wrong relay")
	}
	t.Run("correction connection stays within one call", func(t *testing.T) {
		seen := make(chan string, 1)
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodPost || r.URL.Path != "/v1/audio/transcriptions" || r.ProtoMajor != 1 {
				t.Error("wrong correction request")
			}
			seen <- r.Header.Get("Authorization")
			io.Copy(io.Discard, r.Body)
			io.WriteString(w, `{"text":"你好"}`)
		}))
		defer srv.Close()
		var prior httptrace.GotConnInfo
		for _, call := range []*desktopCall{first, second} {
			if idle := call.link.correction.IdleConnTimeout; idle <= 0 || idle >= 5*time.Second {
				t.Fatal("correction pool must expire before relay")
			}
			call.link.tls.RootCAs.AddCert(srv.Certificate())
			for turn := 0; turn < 2; turn++ {
				asr := call.CaptionASR()
				asr.CorrectURL = srv.URL + "/v1/audio/transcriptions"
				var conn httptrace.GotConnInfo
				connections := 0
				ctx := httptrace.WithClientTrace(context.Background(), &httptrace.ClientTrace{
					GotConn: func(c httptrace.GotConnInfo) { connections++; conn = c },
				})
				got, err := asr.Correct(ctx, make([]byte, 640))
				if err != nil || got != "你好" || connections != 1 || conn.Conn == nil || conn.Reused != (turn != 0) {
					t.Fatalf("turn %d: reuse=%t, err=%v", turn, conn.Reused, err)
				}
				if <-seen != "Bearer "+call.link.token || (conn.Conn == prior.Conn) != (turn == 1) {
					t.Fatal("connection or credential crossed call boundary")
				}
				prior = conn
			}
		}
	})
}

func TestBrowserStageFromReadReceipt(t *testing.T) {
	for _, tc := range []struct{ body, want string }{
		{`{"ok":false,"stage":"launch","timeout":true}`, "launch_timeout"},
		{`{"ok":false,"stage":"navigation"}`, "navigation_failed"},
		{`{"ok":false,"stage":"focus","timeout":true}`, "focus_timeout"},
		{`{"ok":false,"stage":"focus"}`, "focus_failed"},
		{`{"ok":false,"stage":"snapshot"}`, "snapshot_failed"},
		{`{"ok":false,"stage":"sensitive upstream message"}`, "read_failed"},
		{`{"ok":true,"text":"   "}`, "read_failed"},
	} {
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, tc.body) }))
		roots := x509.NewCertPool()
		roots.AddCert(srv.Certificate())
		link := newDesktopLink(strings.TrimPrefix(srv.URL, "https://"), "test", roots)
		link.tools = desktopTools{Names: []string{"browser_navigate"}, Pages: map[string]string{"guide": "https://example.org/"}}
		d := &desktopCall{link: link}
		_, err := d.Read(context.Background(), "browser_navigate", `{"url":"https://example.org/"}`)
		srv.Close()
		if stage, code := Failure(err); stage != "tool" || code != tc.want {
			t.Fatal(stage, code)
		}
	}
}
