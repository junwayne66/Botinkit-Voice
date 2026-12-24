package model

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestExampleAndMalformedConfig(t *testing.T) {
	raw, err := os.ReadFile("../../config.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := Decode(strings.NewReader(string(raw)))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range cfg.Stages {
		if !validStage(s) {
			t.Fatal("example is invalid")
		}
	}
	for _, fragment := range []string{"secret: bad", "stages: {}", "---\nstages: {}"} {
		if _, err := Decode(strings.NewReader(string(raw) + "\n" + fragment)); err == nil {
			t.Fatal("unknown fields, duplicate keys and multiple documents must fail")
		}
	}
	for _, url := range []string{"https://user:fake@example.invalid", "https://example.invalid?token=fake", "https://example.invalid#x", "http://example.invalid", "http://192.0.2.1", "wss://example.invalid"} {
		s := cfg.Stages["llm"]
		s.URL = url
		s.Protocol = strings.Split(url, ":")[0]
		if validStage(s) {
			t.Error("unexpected route accepted")
		}
	}
}

func TestRollingRequiresExplicitASROptIn(t *testing.T) {
	for _, tc := range []struct {
		stage    string
		interval int
		valid    bool
	}{
		{"asr", 0, true}, {"asr", 800, true}, {"asr", 1000, true}, {"asr", 4000, true},
		{"asr", 799, false}, {"asr", 801, false}, {"asr", 4001, false}, {"tts", 800, false}, {"llm", 800, false},
	} {
		cfg := Config{Stages: map[string]Stage{}}
		for _, name := range stageNames {
			stage := Stage{URL: "https://example.invalid/v1/", Protocol: "https", KeyEnv: "VFS_FAKE", Model: name, Probe: "request", TimeoutMS: 1000}
			if name == tc.stage {
				stage.RollingMS = tc.interval
			}
			cfg.Stages[name] = stage
		}
		c := newClient(cfg, nil, func(string) string { return "fixture" })
		ok, _ := Status(c)
		if ok != tc.valid || ok && c.RollingMS() != tc.interval {
			t.Error(tc)
		}
	}
}

func TestMissingKeyNoExternalCall(t *testing.T) {
	var n atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { n.Add(1); io.WriteString(w, catalogJSON) }))
	defer srv.Close()
	cfg := Config{Stages: map[string]Stage{}}
	for _, name := range stageNames {
		cfg.Stages[name] = Stage{Model: name, KeyEnv: "TEST_" + name, URL: srv.URL, Protocol: "https", Probe: "catalog", TimeoutMS: 2000}
	}
	c := newClient(cfg, srv.Client(), func(key string) string {
		if key == "TEST_tts" {
			return ""
		}
		return "test-value"
	})
	ok, report := Status(c)
	raw, _ := json.Marshal(report)
	if ok || !strings.Contains(string(raw), "credential_missing") || strings.Contains(string(raw), "test-value") {
		t.Fatal("misleading or sensitive readiness")
	}
	st, code := Failure(c.BeforeCall(context.Background()))
	if st != "tts" || code != "credential_missing" {
		t.Error(st, code)
	}
	_, err := c.Generate(context.Background(), Request{PCM: []byte{1, 2}, ID: "one"}, nil)
	if err == nil || n.Load() != 0 {
		t.Fatal("incomplete route sent data upstream", n.Load())
	}
}

func TestLegacyStageScopeAndNoRedirect(t *testing.T) {
	var redirected atomic.Int32
	dest := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { redirected.Add(1) }))
	defer dest.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer fake" {
			t.Error("authorization not scoped")
		}
		http.Redirect(w, r, dest.URL, http.StatusTemporaryRedirect)
	}))
	defer srv.Close()
	c := Legacy(srv.URL, map[string]string{"asr": "a", "llm": "l", "tts": "t"}, "fake")
	if !c.BoardEnabled() {
		t.Fatal("legacy board")
	}
	if c.BeforeCall(context.Background()) == nil {
		t.Fatal("redirect accepted")
	}
	if _, err := c.post(context.Background(), "asr", "audio/transcriptions", "unit", "application/json", strings.NewReader("{}")); err == nil || redirected.Load() != 0 {
		t.Fatal("redirected to another destination")
	}
}

func TestProbeCancellationAndTimeLimit(t *testing.T) {
	var hits atomic.Int32
	begun := make(chan struct{})
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			close(begun)
		}
		<-r.Context().Done()
	}))
	defer srv.Close()
	c := configured(t, srv, "catalog")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- c.BeforeCall(ctx) }()
	select {
	case <-begun:
	case <-time.After(time.Second):
		t.Fatal("no catalog request")
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Error("cancellation lost")
		}
	case <-time.After(time.Second):
		t.Fatal("cancellation blocked")
	}
	s := c.stages["asr"]
	s.TimeoutMS = 60
	// New configuration gets a separate client and no previous in-flight probes.
	next := New(Config{Stages: map[string]Stage{"asr": s, "llm": s, "tts": s}}, srv.Client())
	if st, code := Failure(next.before(context.Background(), "asr")); st != "asr" || code != "probe_timeout" {
		t.Error(st, code)
	}
	if hits.Load() > 2 {
		t.Fatal("retried after deadline")
	}
}
