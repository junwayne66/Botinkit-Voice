package main

import (
	"context"
	"crypto/sha256"
	"crypto/x509"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestSpeechBoundary(t *testing.T) {
	info := speechInfo{Token: strings.Repeat("a", 64), Voices: []string{"Tingting"}}
	dir, err := os.MkdirTemp("/tmp", "voice-route-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := filepath.Join(dir, "asr")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	const payload = `{"voice":"unlisted","input":"文本"}`
	upstream := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "" || r.RequestURI != "/v1/audio/transcriptions" {
			t.Error("unexpected upstream authorization or destination")
		}
		// Consume the POST before replying. The one-shot Unix peer closes
		// after the response and can race a writer still sending the body.
		body, err := io.ReadAll(r.Body)
		if err != nil || string(body) != payload {
			t.Error("missing or changed transcription payload")
		}
		w.WriteHeader(http.StatusAccepted)
	})}
	go upstream.Serve(l)
	defer upstream.Close()
	handler := speechHandler(info, "", path)
	for _, tc := range []struct {
		path         string
		auth, origin bool
		want         int
	}{
		{"transcriptions", false, false, 403}, {"transcriptions", true, true, 403},
		{"transcriptions?op=other", true, false, 403}, {"unrelated", true, false, 404},
		{"speech", true, false, 400}, {"transcriptions", true, false, 202},
	} {
		r := httptest.NewRequest("POST", "/v1/audio/"+tc.path, strings.NewReader(payload))
		if tc.auth {
			r.Header.Set("Authorization", "Bearer "+info.Token)
		}
		if tc.origin {
			r.Header.Set("Origin", "http://127.0.0.1")
		}
		w := httptest.NewRecorder()
		handler.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Errorf("%s: got %d, want %d", tc.path, w.Code, tc.want)
		}
	}
}

func TestInstalledChineseVoicesProduceDifferentPCM(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Mac system voices")
	}
	ctx := context.Background()
	voices := installedVoices(ctx)
	if !slices.Contains(voices, "Tingting") || !slices.Contains(voices, "Meijia") {
		t.Skip("both voices required")
	}
	var previous [32]byte
	for _, name := range []string{"Tingting", "Meijia"} {
		b, err := systemVoice(ctx, name, "小刺猬和小猫去散步。")
		if err != nil || len(b) < 44 || string(b[:4]) != "RIFF" {
			t.Fatal("invalid WAV", name, err)
		}
		var pcm []byte
		for offset := 12; offset+8 <= len(b); {
			chunk := string(b[offset : offset+4])
			n := int(binary.LittleEndian.Uint32(b[offset+4:]))
			offset += 8
			if n > len(b)-offset {
				t.Fatal("truncated WAV")
			}
			if chunk == "fmt " && (n < 16 || binary.LittleEndian.Uint16(b[offset:]) != 1 || binary.LittleEndian.Uint16(b[offset+2:]) != 1 || binary.LittleEndian.Uint32(b[offset+4:]) != 24000 || binary.LittleEndian.Uint16(b[offset+14:]) != 16) {
				t.Fatal("unexpected sample format")
			}
			if chunk == "data" {
				pcm = b[offset : offset+n]
			}
			offset += n + n%2
		}
		peak := 0
		for i := 0; i+1 < len(pcm); i += 2 {
			peak = max(peak, int(int16(binary.LittleEndian.Uint16(pcm[i:]))))
		}
		hash := sha256.Sum256(pcm)
		if len(pcm) < 4800 || peak < 100 || hash == previous {
			t.Fatal("missing, quiet or identical waveform", name)
		}
		t.Logf("voice=%s samples=%d positive_peak=%d sha256=%x", name, len(pcm)/2, peak, hash)
		previous = hash
	}
}

func TestInstalledLocaleFields(t *testing.T) {
	text := "Meijia              zh_TW    # 你好\nTingting            zh_CN    # 你好\nUnknown Voice       zh_CN    # example\n"
	if !slices.Equal(chineseVoices(text), []string{"Meijia", "Tingting"}) {
		t.Fatal("missing system synthesizer")
	}
	if len(chineseVoices("Meijia zh_CN\nTingting zh_TW\n")) != 0 {
		t.Fatal("unavailable locale")
	}
}

func TestVoicePickerScopedToMac(t *testing.T) {
	a := fixture(t)
	a.voices = []string{"alloy", "Tingting"}
	r := httptest.NewRequest("GET", "/vfs/voices", nil)
	r.Host = a.host
	r.RemoteAddr = "127.0.0.1:38441"
	for _, status := range []int{403, 200, 404} {
		if status == 200 {
			r.AddCookie(&http.Cookie{Name: sessionCookie, Value: a.key})
		}
		if status == 404 {
			a.voices = nil
		}
		w := httptest.NewRecorder()
		a.ServeHTTP(w, r)
		if w.Code != status || status == 200 && strings.TrimSpace(w.Body.String()) != "[\"alloy\",\"Tingting\"]" {
			t.Fatalf("picker: %d", w.Code)
		}
	}
}

func TestDesktopVoiceListUsesSameOriginAndSession(t *testing.T) {
	a := fixture(t)
	a.voices = []string{"alloy", "Tingting"}
	for _, tc := range []struct {
		origin, site string
		session      bool
		want         int
	}{
		{"", "same-origin", true, 200},
		{"http://" + a.host, "same-origin", true, 200},
		{"https://example.invalid", "", true, 403},
		{"", "cross-site", true, 403},
		{"", "same-origin", false, 403},
	} {
		r := httptest.NewRequest("GET", "/vfs/voices", nil)
		r.RemoteAddr, r.Host = "127.0.0.1:1234", a.host
		if tc.origin != "" {
			r.Header.Set("Origin", tc.origin)
		}
		r.Header.Set("Sec-Fetch-Site", tc.site)
		if tc.session {
			r.AddCookie(&http.Cookie{Name: sessionCookie, Value: a.key})
		}
		w := httptest.NewRecorder()
		a.ServeHTTP(w, r)
		if w.Code != tc.want {
			t.Errorf("voice list %+v: got %d", tc, w.Code)
		}
	}
}

func TestSpeechBridgeBusyAndCancelled(t *testing.T) {
	b := &speechBridge{dir: t.TempDir(), host: "test.invalid"}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // Never start SSH or use a real upstream.
	b.busy.Lock()
	if _, err := b.acquire(ctx); err == nil || err.Error() != "call in progress" {
		t.Fatal("overlapping call admitted")
	}
	b.busy.Unlock()
	for i := 0; i < 2; i++ {
		if _, err := b.acquire(ctx); err == nil || err.Error() == "call in progress" {
			t.Fatal("lock not released on failure")
		}
		if entries, err := os.ReadDir(b.dir); err != nil || len(entries) != 0 {
			t.Fatal("cancelled call published identity")
		}
	}
}

func TestSpeechCertificateValidBeyondTwoHours(t *testing.T) {
	listener, info, err := speechListener()
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	cert, err := x509.ParseCertificate(info.Certificate)
	if err != nil {
		t.Fatal(err)
	}
	roots := x509.NewCertPool()
	roots.AddCert(cert)
	_, err = cert.Verify(x509.VerifyOptions{DNSName: "host.docker.internal", Roots: roots, CurrentTime: time.Now().Add(2*time.Hour + time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
}
