package main

import (
	"bytes"
	"crypto/tls"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"vfs.local/server/app/model"
	"vfs.local/server/app/server"
)

func TestAccess(t *testing.T) {
	for _, bad := range []string{"127.0.0.1", "0.0.0.0", "::1", "1.1.1.1", "", "::ffff:192.168.1.9"} {
		if _, err := peers("192.168.1.5", bad); err == nil {
			t.Errorf("accepted invalid peer")
		}
		if _, err := peers(bad, "192.168.1.5"); err == nil {
			t.Errorf("accepted invalid listener")
		}
	}
	allowed, err := peers("192.168.1.4", "192.168.1.5,192.168.1.6")
	if err != nil || len(allowed) != 3 {
		t.Fatal("private peers")
	}
}
func TestConfigFailureIsLocal(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	os.WriteFile(path, []byte("key: private-do-not-print"), 0600)
	for _, path := range []string{"", path, path + "-missing"} {
		t.Setenv("VFS_CONFIG", path)
		c := loadModel()
		if ok, _ := model.Status(c); ok {
			t.Fatal("bad configuration is ready")
		}
	}
}
func TestHealthTrustAndConfig(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("VFS_CONFIG", "../../config.example.yaml")
	for _, key := range []string{"VFS_ASR_KEY", "VFS_LLM_KEY", "VFS_TTS_KEY"} {
		t.Setenv(key, "fixture-only")
	}
	c := loadModel()
	if !c.BoardEnabled() {
		t.Fatal("missing YAML capability")
	}
	cert, err := server.Certificate("127.0.0.1", dir)
	if err != nil {
		t.Fatal(err)
	}
	s := httptest.NewUnstartedServer(server.New([]string{"127.0.0.1"}, filepath.Join(dir, "admit"), c))
	s.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
	s.StartTLS()
	defer s.Close()
	addr := s.Listener.Addr().String()
	if _, err := check(addr, t.TempDir(), false); err == nil {
		t.Fatal("no trust anchor")
	}
	health, err := check(addr, dir, false)
	if err != nil || !bytes.Contains(health, []byte(server.Version)) || bytes.Contains(health, []byte("model")) {
		t.Fatal("health", err)
	}
	ready, err := check(addr, dir, true)
	if err != nil || bytes.Count(ready, []byte("unknown")) != 3 || bytes.Contains(ready, []byte("fixture-only")) {
		t.Fatal("readiness", err)
	}
	if _, err := server.Certificate("127.0.0.1", dir); err != nil {
		t.Fatal(err)
	}
	if _, err := check(addr, dir, false); err == nil {
		t.Fatal("stale identity accepted")
	}
}
