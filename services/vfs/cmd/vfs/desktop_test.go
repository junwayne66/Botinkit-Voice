package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"vfs.local/server/app/server"
)

func TestPublicCertificateOnly(t *testing.T) {
	dir := t.TempDir()
	if _, err := publicCertificate(dir); err == nil {
		t.Fatal("missing cert")
	}
	if _, err := server.Certificate("172.22.0.2", dir); err != nil {
		t.Fatal(err)
	}
	data, err := publicCertificate(dir)
	if err != nil || !bytes.HasPrefix(data, []byte("-----BEGIN CERTIFICATE-----")) {
		t.Fatal("no public identity")
	}
	key, err := os.ReadFile(filepath.Join(dir, "vfs.key"))
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, "vfs.crt"), append(data, key...), 0600); err != nil {
		t.Fatal(err)
	}
	if data, err = publicCertificate(dir); err == nil || len(data) > 0 {
		t.Fatal("non-certificate output")
	}
}
func TestMountedGatewayKey(t *testing.T) {
	dir := t.TempDir()
	cfg := filepath.Join(dir, "routes.yaml")
	key := filepath.Join(dir, "key")
	data, err := os.ReadFile("../../config.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, stage := range []string{"ASR", "LLM", "TTS"} {
		data = bytes.ReplaceAll(data, []byte("VFS_"+stage+"_KEY"), []byte("VFS_CASCADE_KEY"))
	}
	if os.WriteFile(cfg, data, 0600) != nil {
		t.Fatal("cannot write synthetic routes")
	}
	t.Setenv("VFS_CONFIG", cfg)
	t.Setenv("VFS_CASCADE_KEY", "not-used")
	t.Setenv("VFS_CASCADE_KEY_FILE", key)
	if ok, _ := loadModel().Status(); ok {
		t.Fatal("missing mounted file must fail closed")
	}
	if os.WriteFile(key, []byte("fixture-only\n"), 0600) != nil {
		t.Fatal("test key")
	}
	if ok, _ := loadModel().Status(); !ok {
		t.Fatal("credential mount rejected")
	}
	if os.Getenv("VFS_CASCADE_KEY") != "not-used" {
		t.Fatal("environment was mutated")
	}
	if os.WriteFile(key, []byte("a\nb"), 0600) != nil {
		t.Fatal("test key")
	}
	if ok, _ := loadModel().Status(); ok {
		t.Fatal("multiline key")
	}
}
