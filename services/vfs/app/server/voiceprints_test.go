package server

import (
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"vfs.local/server/app/meeting"
	"vfs.local/server/app/voiceprint"
)

func TestDesktopRosterAdmission(t *testing.T) {
	dir := ticketFixtureDir(t)
	registry, err := voiceprint.Open(filepath.Join(t.TempDir(), "voice.box"), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	h := NewDesktop([]string{"127.0.0.1"}, dir, localOnly{}, nil, registry, nil, nil)
	admin := issued(t, "mac-voiceprints", dir)
	desktop := issued(t, "mac-desktop", dir)
	for _, tc := range []struct {
		scheme, token, origin string
		want                  int
	}{
		{"https", "", "", 401}, {"https", desktop, "", 401}, {"http", admin, "", 403}, {"https", admin, "https://app.invalid", 401}, {"https", admin, "", 200}, {"https", admin, "", 401},
	} {
		r := httptest.NewRequest(http.MethodPost, tc.scheme+"://vfs.invalid/vfs/voiceprints", strings.NewReader(`{"op":"list"}`))
		r.RemoteAddr = "127.0.0.1:1234"
		if tc.token != "" {
			r.Header.Set("Authorization", "Bearer "+tc.token)
		}
		if tc.origin != "" {
			r.Header.Set("Origin", tc.origin)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != tc.want || rec.Code == 200 && rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatal("request status", rec.Code, tc.want)
		}
	}
	if !redeem("mac-desktop", desktop, dir) {
		t.Fatal("ordinary calls affected")
	}
}

func TestMeetingNativeAdmission(t *testing.T) {
	dir := ticketFixtureDir(t)
	store, err := meeting.Open(t.TempDir(), make([]byte, 32))
	if err != nil {
		t.Fatal(err)
	}
	h := NewDesktop([]string{"127.0.0.1"}, dir, localOnly{}, nil, nil, store, nil)
	ticket := issued(t, "mac-meetings", dir)
	for _, tc := range []struct {
		key, origin string
		want        int
	}{
		{issued(t, "mac-desktop", dir), "", 401}, {issued(t, "mac-voiceprints", dir), "", 401},
		{ticket, "https://app.invalid", 401}, {ticket, "", 200}, {ticket, "", 401},
	} {
		r := httptest.NewRequest(http.MethodPost, "https://vfs.invalid/vfs/meetings", strings.NewReader(`{"op":"list"}`))
		r.RemoteAddr = "127.0.0.1:1234"
		r.Header.Set("Authorization", "Bearer "+tc.key)
		if tc.origin != "" {
			r.Header.Set("Origin", tc.origin)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != tc.want || rec.Header().Get("Cache-Control") != "no-store" {
			t.Fatal(rec.Code, tc.want)
		}
	}
}
