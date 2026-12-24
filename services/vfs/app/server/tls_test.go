package server

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCertificateForIP(t *testing.T) {
	dir := t.TempDir()
	if _, err := Certificate("not-an-ip", dir); err == nil {
		t.Fatal("expected an IP address")
	}
	var last []byte
	for i := 0; i < 2; i++ {
		pair, err := Certificate("127.0.0.1", dir)
		if err != nil {
			t.Fatal(err)
		}
		key := filepath.Join(dir, "vfs.key")
		disk, err := tls.LoadX509KeyPair(filepath.Join(dir, "vfs.crt"), key)
		if err != nil {
			t.Fatal(err)
		}
		raw := pair.Certificate[0]
		if bytes.Equal(last, raw) || !bytes.Equal(raw, disk.Certificate[0]) {
			t.Fatal("certificate must rotate and match the public file")
		}
		last = raw
		cert, err := x509.ParseCertificate(raw)
		if err != nil {
			t.Fatal(err)
		}
		roots := x509.NewCertPool()
		roots.AddCert(cert)
		if _, err := cert.Verify(x509.VerifyOptions{Roots: roots, DNSName: "127.0.0.1", CurrentTime: time.Now().Add(-time.Minute)}); err != nil {
			t.Fatal(err)
		}
		if cert.VerifyHostname("127.0.0.2") == nil || cert.Subject.CommonName != "vfs" || cert.NotAfter.Sub(cert.NotBefore) != 30*24*time.Hour {
			t.Fatal("certificate identity or validity mismatch")
		}
		if f, err := os.Stat(key); err != nil || f.Mode().Perm() != 0600 {
			t.Fatal("private key permissions")
		}
	}
}

func TestCertificateFailsWithoutWritableFiles(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "vfs.key"), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := Certificate("127.0.0.1", dir); err == nil {
		t.Fatal("unexpected success with a directory at the key path")
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 1 {
		t.Fatal("a failed write left a partial file")
	}
}
