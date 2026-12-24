package model

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func configured(t *testing.T, s *httptest.Server, mode string) *Client {
	t.Helper()
	t.Setenv("VFS_UNIT_FAKE_TOKEN", "not-a-real-credential")
	cfg := Config{Stages: map[string]Stage{}}
	for _, k := range stageNames {
		cfg.Stages[k] = Stage{URL: s.URL + "/v1", Protocol: "https", KeyEnv: "VFS_UNIT_FAKE_TOKEN", Model: k, Probe: mode, TimeoutMS: 2000}
	}
	return New(cfg, s.Client())
}

const catalogJSON = `{"data":[{"id":"asr"},{"id":"llm"},{"id":"tts"}]}`

func TestReadinessIsLocalAndProbeIsDemandDriven(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		if r.Method != "GET" || r.URL.Path != "/v1/models" || r.Header.Get("Authorization") != "Bearer not-a-real-credential" {
			t.Error("unexpected probe")
		}
		io.WriteString(w, catalogJSON)
	}))
	defer srv.Close()
	c := configured(t, srv, "catalog")
	for i := 0; i < 12; i++ {
		ok, status := Status(c)
		b, _ := json.Marshal(status)
		if !ok || !strings.Contains(string(b), "unknown") || strings.Contains(string(b), "credential") || len(b) > 850 {
			t.Fatal("bad local status")
		}
	}
	if n.Load() != 0 {
		t.Fatal("polling /ready hit upstream")
	}
	if err := c.BeforeCall(context.Background()); err != nil || n.Load() != 1 {
		t.Fatalf("call: %v, probes %d", err, n.Load())
	}
	for _, k := range stageNames {
		if err := c.before(context.Background(), k); err != nil {
			t.Fatal(err)
		}
	}
	if n.Load() != 4 {
		t.Fatalf("request probes: %d", n.Load())
	}
}

func TestProbeRetryBoundsAndNoReplay(t *testing.T) {
	for _, tc := range []struct {
		status, count int
		code          string
	}{{503, 5, "probe_exhausted"}, {401, 1, "auth_denied"}, {404, 1, "probe_rejected"}, {429, 5, "probe_exhausted"}} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			var n atomic.Int32
			srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { n.Add(1); w.WriteHeader(tc.status) }))
			defer srv.Close()
			c := configured(t, srv, "catalog")
			err := c.before(context.Background(), "llm")
			st, code := Failure(err)
			if n.Load() != int32(tc.count) || st != "llm" || code != tc.code {
				t.Fatalf("%d %v", n.Load(), err)
			}
			n.Store(0)
			c = configured(t, srv, "request")
			if err := c.BeforeCall(context.Background()); err != nil {
				t.Fatal(err)
			}
			if err := c.before(context.Background(), "tts"); err != nil {
				t.Fatal(err)
			}
			_, err = c.post(context.Background(), "tts", "audio/speech", "test", "application/json", strings.NewReader("{}"))
			if err == nil || n.Load() != 1 {
				t.Fatalf("generation sent %d times", n.Load())
			}
		})
	}
}

func TestPendingProbeJoinAndCancel(t *testing.T) {
	started, done := make(chan struct{}), make(chan struct{})
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			close(started)
		}
		select {
		case <-done:
			io.WriteString(w, catalogJSON)
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	c := configured(t, srv, "catalog")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		if c.before(ctx, "llm") == nil {
			t.Error("cancel ignored")
		}
	}()
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		close(done)
		t.Fatal("no probe")
	}
	go func() {
		defer wg.Done()
		if err := c.before(context.Background(), "asr"); err != nil {
			t.Error(err)
		}
	}()
	limit := time.Now().Add(time.Second)
	for time.Now().Before(limit) {
		c.mu.Lock()
		joined := false
		for _, f := range c.flights {
			joined = joined || f.waiters == 2
		}
		c.mu.Unlock()
		if joined {
			break
		}
		time.Sleep(time.Millisecond)
	}
	cancel()
	close(done)
	wg.Wait()
	if hits.Load() != 1 {
		t.Fatalf("shared probe sent %d", hits.Load())
	}
}

func TestNoFallbackForMissingModel(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"data":[{"id":"asr"},{"id":"tts"}]}`)
	}))
	defer srv.Close()
	c := configured(t, srv, "catalog")
	stage, code := Failure(c.BeforeCall(context.Background()))
	if stage != "llm" || code != "model_missing" {
		t.Fatal(stage, code)
	}
}
