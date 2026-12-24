package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"vfs.local/server/app/model"
)

func TestCaptionOptIn(t *testing.T) {
	var probes atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		probes.Add(1)
		if r.Method != "GET" || r.URL.Path != "/v1/models" {
			t.Error("unexpected model request")
		}
		io.WriteString(w, `{"data":[{"id":"chat"},{"id":"speak"}]}`)
	}))
	defer srv.Close()
	client := model.Legacy(srv.URL+"/v1", map[string]string{"llm": "chat", "tts": "speak"}, "fixture")
	t.Setenv("VFS_ZIP_WS", "")
	t.Setenv("VFS_QWEN_POST", "")
	t.Setenv("VFS_CORRECT_TIMEOUT_MS", "")
	if p, err := captionProvider(client); err != nil || p != client {
		t.Fatal("default provider changed")
	}
	t.Setenv("VFS_ZIP_WS", "ws://127.0.0.1:38002/v1/audio/stream")
	p, err := captionProvider(client)
	if err != nil {
		t.Fatal(err)
	}
	type live interface{ CaptionASR() model.LiveASR }
	a := p.(live).CaptionASR()
	if a.CorrectTimeout != 900*time.Millisecond || a.CorrectURL != "" {
		t.Fatal("unexpected streaming defaults")
	}
	if ok, _ := model.Status(p); !ok || probes.Load() != 0 {
		t.Fatal("local readiness depends on old ASR")
	}
	if err := p.BeforeCall(context.Background()); err != nil || probes.Load() != 1 {
		t.Fatalf("expected one shared response-stage probe: %v", err)
	}
	if ok, _ := model.Status(client); ok {
		t.Fatal("original client was modified")
	}
	t.Setenv("VFS_QWEN_POST", "http://127.0.0.1:38130/v1/audio/transcriptions")
	t.Setenv("VFS_CORRECT_TIMEOUT_MS", "5000")
	p, err = captionProvider(client)
	if err != nil || p.(live).CaptionASR().CorrectTimeout != 5*time.Second {
		t.Fatal("configured timeout")
	}
	for _, bad := range []string{"0", "5001", "x"} {
		t.Setenv("VFS_CORRECT_TIMEOUT_MS", bad)
		if _, err := captionProvider(client); err == nil {
			t.Error("invalid timeout accepted")
		}
	}
	t.Setenv("VFS_CORRECT_TIMEOUT_MS", "1")
	t.Setenv("VFS_QWEN_POST", "http://example.org/v1/audio/transcriptions")
	if _, err := captionProvider(client); err == nil {
		t.Error("non-local correction accepted")
	}
	t.Setenv("VFS_QWEN_POST", "http://127.0.0.1:38130/v1/audio/transcriptions")
	for _, bad := range []string{"", "ws://127.0.0.1:70000/v1/audio/stream", "ws://example.org/v1/audio/stream"} {
		t.Setenv("VFS_ZIP_WS", bad)
		if _, err := captionProvider(client); err == nil {
			t.Error("invalid streaming configuration accepted")
		}
	}
}

func TestCaptionsRequireResponseStages(t *testing.T) {
	t.Setenv("VFS_ZIP_WS", "ws://127.0.0.1:38002/v1/audio/stream")
	t.Setenv("VFS_QWEN_POST", "")
	t.Setenv("VFS_CORRECT_TIMEOUT_MS", "")
	for _, missing := range []string{"llm", "tts"} {
		names := map[string]string{"llm": "chat", "tts": "speak"}
		delete(names, missing)
		p, err := captionProvider(model.Legacy("http://127.0.0.1:1/v1", names, "fixture"))
		if err != nil {
			t.Fatal(err)
		}
		stage, _ := model.Failure(p.BeforeCall(context.Background()))
		if ok, _ := model.Status(p); ok || stage != missing {
			t.Fatalf("missing %s not rejected", missing)
		}
	}
}
