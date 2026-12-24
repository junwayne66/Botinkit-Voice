package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestDockerRelayUsesCertificateIdentityAndFreshTickets(t *testing.T) {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := x509.Certificate{SerialNumber: big.NewInt(1), IPAddresses: []net.IP{net.IPv4(172, 21, 0, 2)}, NotBefore: time.Now().Add(-time.Minute), NotAfter: time.Now().Add(time.Minute), ExtKeyUsage: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth}}
	der, err := x509.CreateCertificate(rand.Reader, &tmpl, &tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	cert := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	var calls atomic.Int32
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ready" {
			if r.Header.Get("Authorization") != "" {
				t.Error("ticket on readiness")
			}
			io.WriteString(w, `{"version":"go","calls":0}`)
			return
		}
		seq := calls.Add(1)
		if r.URL.Path != "/vfs" || r.Header.Get("Device-Id") != "mac-desktop" || r.Header.Get("Authorization") != fmt.Sprintf("Bearer t%d", seq) {
			t.Error("bad call enrollment")
		}
		u := websocket.Upgrader{Subprotocols: []string{"vfs.v1"}}
		c, e := u.Upgrade(w, r, nil)
		if e != nil {
			t.Error(e)
			return
		}
		c.Close()
	}))
	s.TLS = &tls.Config{Certificates: []tls.Certificate{{Certificate: [][]byte{der}, PrivateKey: key}}}
	s.StartTLS()
	defer s.Close()
	tickets := 0
	d := dockerHost{addr: s.Listener.Addr().String(), run: func(ctx context.Context, args ...string) ([]byte, error) {
		if len(args) == 1 && args[0] == "public-cert" {
			return cert, nil
		}
		if len(args) != 2 || args[0] != "ticket" || args[1] != "mac-desktop" {
			t.Fatal("unexpected command")
		}
		tickets++
		return []byte(fmt.Sprintf("t%d\n", tickets)), nil
	}}
	p := readiness{discover: d.discover}
	if !p.check(context.Background()) || tickets != 0 {
		t.Fatal("bad discovery")
	}
	for i := 0; i < 2; i++ {
		c, err := d.dial(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		c.Close()
	}
	if tickets != 2 {
		t.Fatal("ticket reused")
	}
	d.run = func(ctx context.Context, args ...string) ([]byte, error) {
		if args[0] != "public-cert" {
			t.Fatal("ticket without identity")
		}
		return []byte("invalid"), nil
	}
	if _, err := d.dial(context.Background()); err == nil {
		t.Fatal("missing trust anchor")
	}
}
