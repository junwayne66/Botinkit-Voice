package main

import (
	"context"
	"encoding/pem"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func readyRequest() *http.Request {
	req := httptest.NewRequest(http.MethodGet, "/ready", nil)
	req.RemoteAddr = "127.0.0.1:1234"
	req.Host = host
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	return req
}

func TestReadinessOriginGate(t *testing.T) {
	a := fixture(t)
	for _, bad := range []string{"host", "method", "origin", "cross-site", "query"} {
		req := readyRequest()
		switch bad {
		case "host":
			req.Host = "example.invalid"
		case "method":
			req.Method = http.MethodPost
		case "origin":
			req.Header.Set("Origin", "https://example.invalid")
		case "cross-site":
			req.Header.Set("Sec-Fetch-Site", "cross-site")
		case "query":
			req.RequestURI += "?ping"
		}
		r := httptest.NewRecorder()
		a.ServeHTTP(r, req)
		if r.Code != http.StatusForbidden {
			t.Error(bad, r.Code)
		}
	}
}

func TestReadinessRequiresUpstream(t *testing.T) {
	a := fixture(t)
	r := httptest.NewRecorder()
	a.ServeHTTP(r, readyRequest())
	if r.Code != 503 || strings.TrimSpace(r.Body.String()) != `{"ready":false}` {
		t.Fatalf("unconfigured probe: %d", r.Code)
	}
}

func TestReadinessTLSAndSharedCache(t *testing.T) {
	var requests, discoveries atomic.Int32
	var offline atomic.Bool
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		requests.Add(1)
		if req.Method != "GET" || req.URL.RequestURI() != "/ready" || req.Header.Get("Authorization") != "" ||
			req.Header.Get("Cookie") != "" || req.Header.Get("Device-Id") != "" {
			t.Error("unexpected readiness request")
		}
		if offline.Load() {
			http.Error(w, "private failure details", 503)
			return
		}
		_, _ = w.Write([]byte(`{"version":"vfs-python-1","calls":0}`))
	}))
	defer up.Close()
	a := fixture(t)
	a.readiness.discover = func(ctx context.Context) (string, *http.Client) {
		discoveries.Add(1)
		deadline, set := ctx.Deadline()
		if !set || time.Until(deadline) > 4*time.Second {
			t.Error("missing probe deadline")
		}
		cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: up.Certificate().Raw})
		return up.URL + "/ready", readyClient(cert)
	}
	check := func(code int, body string) {
		req := readyRequest()
		req.Header.Set("Authorization", "Bearer ignored")
		req.Header.Set("Cookie", "ignored=fixture")
		r := httptest.NewRecorder()
		a.ServeHTTP(r, req)
		if r.Code != code || strings.TrimSpace(r.Body.String()) != body || r.Header().Get("Content-Type") != "application/json" ||
			r.Header().Get("Cache-Control") != "no-store" || r.Header().Get("Set-Cookie") != "" {
			t.Errorf("unexpected readiness response %d", r.Code)
		}
	}
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() { defer wg.Done(); check(200, `{"ready":true}`) }()
	}
	wg.Wait()
	if requests.Load() != 1 || discoveries.Load() != 1 {
		t.Fatal("concurrent tabs repeated readiness")
	}
	offline.Store(true)
	a.readiness.nextCheck = time.Time{}
	check(503, `{"ready":false}`)
	offline.Store(false)
	a.readiness.nextCheck = time.Time{}
	check(200, `{"ready":true}`)
	if requests.Load() != 3 || discoveries.Load() != 1 {
		t.Fatal("status transition did not reuse certificate")
	}
}

func TestReadinessRejectsInvalidResponse(t *testing.T) {
	if readyClient([]byte("not a certificate")) != nil {
		t.Fatal("invalid trust anchor")
	}
	up := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/redirect":
			http.Redirect(w, r, "/redirected", http.StatusFound)
		case "/redirected":
			t.Error("followed redirect")
		case "/malformed":
			_, _ = w.Write([]byte(`{"version":"vfs-python-1","calls":0} extra`))
		case "/unrelated":
			_, _ = w.Write([]byte(`{"ready":true}`))
		case "/oversize":
			_, _ = w.Write([]byte(`{"version":"vfs-python-1","calls":0}` + strings.Repeat(" ", 1100)))
		case "/slow":
			<-r.Context().Done()
		}
	}))
	defer up.Close()
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: up.Certificate().Raw})
	for _, path := range []string{"/redirect", "/malformed", "/unrelated", "/oversize", "/slow"} {
		p := readiness{url: up.URL + path, client: readyClient(cert)}
		ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
		if p.check(ctx) {
			t.Error("accepted", path)
		}
		if path == "/slow" && ctx.Err() != context.DeadlineExceeded {
			t.Error("slow probe did not expire")
		}
		cancel()
	}
}

func TestReadinessDiscoveryBackoff(t *testing.T) {
	discoveries := 0
	p := readiness{discover: func(context.Context) (string, *http.Client) { discoveries++; return "", nil }}
	for i := 0; i < 3; i++ {
		p.nextCheck = time.Time{}
		if p.check(context.Background()) {
			t.Fatal("reported ready without certificate")
		}
	}
	if discoveries != 1 {
		t.Fatal("repeated discovery without cooldown")
	}
}
