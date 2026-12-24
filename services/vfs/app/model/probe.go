package model

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"math/rand/v2"
	"net/http"
	"sync"
	"time"
)

const probeBudget = 3 * time.Second
const maxAttempts = 5

// Only share in-flight read-only catalogs within one endpoint and credential scope.
type probeKey struct {
	base, keyRef string
	timeoutMS    int
}
type flight struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	ids     map[string]bool
	code    string
}

func (c *Client) BeforeCall(ctx context.Context) error {
	if c.configErr != nil {
		return c.configErr
	}
	groups := map[probeKey][]string{}
	for _, stage := range stageNames {
		s := c.stages[stage]
		if s.Probe == "catalog" {
			key := probeKey{s.URL, s.KeyEnv, s.TimeoutMS}
			groups[key] = append(groups[key], stage)
		}
	}
	// Distinct destinations run in parallel under one call deadline.
	var wg sync.WaitGroup
	results := make(chan error, len(groups))
	for key, names := range groups {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ids, code := c.catalog(ctx, key, names[0])
			var first error
			for _, name := range names {
				if err := c.checkCatalog(ctx, name, ids, code); err != nil && first == nil {
					first = err
				}
			}
			results <- first
		}()
	}
	wg.Wait()
	close(results)
	for err := range results {
		if err != nil {
			return err
		}
	}
	return ctx.Err()
}

func (c *Client) before(ctx context.Context, stage string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if code := c.invalid[stage]; code != "" {
		return fail(stage, code)
	}
	s, configured := c.stages[stage]
	if !configured {
		return fail(stage, "configuration_missing")
	}
	if s.Probe == "request" {
		return nil
	}
	ids, code := c.catalog(ctx, probeKey{s.URL, s.KeyEnv, s.TimeoutMS}, stage)
	return c.checkCatalog(ctx, stage, ids, code)
}

func (c *Client) checkCatalog(ctx context.Context, stage string, ids map[string]bool, code string) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if code == "" && !ids[c.stages[stage].Model] {
		code = "model_missing"
	}
	if code != "" {
		c.observed(stage, code)
		return fail(stage, code)
	}
	c.observed(stage, "listed")
	return nil
}

func (c *Client) catalog(ctx context.Context, key probeKey, stage string) (map[string]bool, string) {
	if ctx.Err() != nil {
		return nil, "cancelled"
	}
	c.mu.Lock()
	f := c.flights[key]
	if f == nil {
		budget := min(time.Duration(key.timeoutMS)*time.Millisecond, probeBudget)
		probe, cancel := context.WithTimeout(context.Background(), budget)
		f = &flight{done: make(chan struct{}), cancel: cancel}
		c.flights[key] = f
		go func() {
			defer cancel()
			f.ids, f.code = c.probe(probe, stage)
			c.mu.Lock()
			if c.flights[key] == f {
				delete(c.flights, key)
			}
			close(f.done)
			c.mu.Unlock()
		}()
	}
	f.waiters++
	c.mu.Unlock()
	select {
	case <-f.done:
		return f.ids, f.code
	case <-ctx.Done():
		c.mu.Lock()
		f.waiters--
		if f.waiters == 0 {
			if c.flights[key] == f {
				delete(c.flights, key)
			}
			f.cancel()
		}
		c.mu.Unlock()
		return nil, "cancelled"
	}
}

func (c *Client) probe(ctx context.Context, stage string) (map[string]bool, string) {
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if ctx.Err() != nil {
			return nil, "probe_timeout"
		}
		ids, code, retry := c.readCatalog(ctx, stage)
		if ctx.Err() != nil {
			return nil, "probe_timeout"
		}
		if !retry {
			return ids, code
		}
		if attempt == maxAttempts-1 {
			break
		}
		backoff := time.Duration(25<<attempt) * time.Millisecond
		timer := time.NewTimer(backoff + rand.N(backoff))
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, "probe_timeout"
		case <-timer.C:
		}
	}
	return nil, "probe_exhausted"
}

func (c *Client) readCatalog(ctx context.Context, stage string) (map[string]bool, string, bool) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.stages[stage].URL+"models", nil)
	if err != nil {
		return nil, "configuration_missing", false
	}
	req.Header.Set("Authorization", "Bearer "+c.keys[stage])
	resp, err := c.http.Do(req)
	if err != nil {
		if trustError(err) {
			return nil, "tls_failed", false
		}
		return nil, "unreachable", true
	}
	defer resp.Body.Close()
	if n := resp.StatusCode; n != http.StatusOK {
		if n == 401 || n == 403 {
			return nil, "auth_denied", false
		}
		return nil, "probe_rejected", n == 408 || n == 429 || n == 500 || n == 502 || n == 503 || n == 504
	}
	var list struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20+1))
	if err != nil {
		return nil, "unreachable", true
	}
	if len(b) > 1<<20 || json.Unmarshal(b, &list) != nil || list.Data == nil {
		return nil, "bad_catalog", false
	}
	ids := map[string]bool{}
	for _, v := range list.Data {
		ids[v.ID] = true
	}
	return ids, "", false
}

func trustError(err error) bool {
	var cert *tls.CertificateVerificationError
	var auth x509.UnknownAuthorityError
	var protocol tls.RecordHeaderError
	return errors.As(err, &cert) || errors.As(err, &auth) || errors.As(err, &protocol)
}

// The transport owns the deadline until the streaming body is closed.
type responseBody struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b *responseBody) Close() error { defer b.cancel(); return b.ReadCloser.Close() }

func (c *Client) post(ctx context.Context, stage, path, id, contentType string, body io.Reader) (*http.Response, error) {
	s := c.stages[stage]
	reqCtx, cancel := context.WithTimeout(ctx, time.Duration(s.TimeoutMS)*time.Millisecond)
	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, s.URL+path, body)
	if err != nil {
		cancel()
		return nil, fail(stage, "configuration_missing")
	}
	req.Header.Set("X-Request-ID", id)
	req.Header.Set("Authorization", "Bearer "+c.keys[stage])
	req.Header.Set("Content-Type", contentType)
	req.GetBody = nil
	res, err := c.http.Do(req)
	if err == nil && res.StatusCode >= 200 && res.StatusCode < 300 {
		res.Body = &responseBody{ReadCloser: res.Body, cancel: cancel}
		return res, nil
	}
	code := "request_failed"
	switch {
	case reqCtx.Err() != nil:
		code = "timeout"
	case trustError(err):
		code = "tls_failed"
	case res != nil && (res.StatusCode == 401 || res.StatusCode == 403):
		code = "auth_denied"
	}
	cancel()
	if res != nil {
		res.Body.Close()
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	c.observed(stage, code)
	return nil, fail(stage, code)
}
