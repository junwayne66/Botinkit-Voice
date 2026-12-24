package server

import (
	"crypto/rand"
	"crypto/rsa"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"time"
)

// Certificate creates a fresh self-signed identity for this VFS listener.
func Certificate(host, dir string) (tls.Certificate, error) {
	ip := net.ParseIP(host)
	if ip == nil {
		return tls.Certificate{}, errors.New("certificate host must be an IP address")
	}
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return tls.Certificate{}, err
	}
	serial, err := rand.Int(rand.Reader, new(big.Int).Lsh(big.NewInt(1), 128))
	if err != nil {
		return tls.Certificate{}, err
	}
	// Allow modest client clock skew while keeping the 30-day validity.
	now := time.Now().Add(-2 * time.Minute)
	cert := &x509.Certificate{
		SerialNumber: serial, Subject: pkix.Name{CommonName: "vfs"},
		IPAddresses: []net.IP{ip},
		NotBefore:   now, NotAfter: now.Add(30 * 24 * time.Hour),
		KeyUsage:    x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	}
	der, err := x509.CreateCertificate(rand.Reader, cert, cert, &key.PublicKey, key)
	if err != nil {
		return tls.Certificate{}, err
	}
	if err := writePEM(dir, "vfs.key", "RSA PRIVATE KEY", x509.MarshalPKCS1PrivateKey(key)); err != nil {
		return tls.Certificate{}, err
	}
	if err := writePEM(dir, "vfs.crt", "CERTIFICATE", der); err != nil {
		return tls.Certificate{}, err
	}
	return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: key}, nil
}

// Replacing a private file also replaces any stale permissions on the old key.
func writePEM(dir, filename, kind string, der []byte) error {
	f, err := os.CreateTemp(dir, ".vfs-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err := pem.Encode(f, &pem.Block{Type: kind, Bytes: der}); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(dir, filename))
}
