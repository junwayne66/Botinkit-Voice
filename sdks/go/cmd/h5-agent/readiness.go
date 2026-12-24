package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"io"
	"net/http"
	"sync"
	"time"
)

// Share a single probe between tabs. The certificate lives in memory across probes.
type readiness struct {
	mu                       sync.Mutex
	discover                 func(context.Context) (string, *http.Client)
	url                      string
	client                   *http.Client
	nextCheck, nextDiscovery time.Time
	ok                       bool
}

func (p *readiness) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ok := p.check(r.Context())
	w.Header().Set("Content-Type", "application/json")
	if !ok {
		w.WriteHeader(http.StatusServiceUnavailable)
	}
	_ = json.NewEncoder(w).Encode(struct {
		Ready bool `json:"ready"`
	}{ok})
}

func (p *readiness) check(ctx context.Context) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	if time.Now().Before(p.nextCheck) {
		return p.ok
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	p.ok = p.probe(ctx)
	p.nextCheck = time.Now().Add(5 * time.Second)
	return p.ok
}

func (p *readiness) probe(ctx context.Context) bool {
	if p.client == nil {
		if p.discover == nil || time.Now().Before(p.nextDiscovery) {
			return false
		}
		p.nextDiscovery = time.Now().Add(30 * time.Second)
		p.url, p.client = p.discover(ctx)
		if p.client == nil {
			return false
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, p.url, nil)
	if err != nil {
		return false
	}
	res, err := p.client.Do(req)
	if err != nil {
		// A redeploy can rotate the self-signed VFS certificate or the LAN address.
		if ctx.Err() != context.Canceled && time.Now().After(p.nextDiscovery) {
			p.client = nil
		}
		return false
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return false
	}
	var status struct {
		Version string `json:"version"`
		Calls   *int   `json:"calls"`
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, 1025))
	return err == nil && len(data) <= 1024 && json.Unmarshal(data, &status) == nil &&
		status.Version != "" && status.Calls != nil && *status.Calls >= 0
}

func discoverReady(ctx context.Context) (string, *http.Client) {
	addr, cert, err := composeMetadata(ctx, false)
	if err != nil {
		return "", nil
	}
	return "https://" + addr + "/ready", readyClient(cert)
}

func readyClient(cert []byte) *http.Client {
	return readyClientFor(cert, "")
}

func readyClientFor(cert []byte, name string) *http.Client {
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(cert) {
		return nil
	}
	return &http.Client{
		Transport: &http.Transport{
			TLSClientConfig:   &tls.Config{RootCAs: roots, ServerName: name, MinVersion: tls.VersionTLS12},
			DisableKeepAlives: true,
		},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}
