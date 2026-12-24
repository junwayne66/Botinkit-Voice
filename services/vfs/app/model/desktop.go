package model

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"time"
)

// Only the dedicated Mac deployment mounts this directory. A connection
// snapshots the local relay identity once, after the VFS ticket is redeemed.
type desktopHost struct {
	*Client
	file string
}

func (c *Client) WithDesktop(file string) SplitProvider {
	return &desktopHost{c, file}
}

type desktopLink struct {
	tools      desktopTools
	base       string
	token      string
	tls        *tls.Config
	voices     []string
	correction *http.Transport
}

type desktopCall struct {
	*Client
	link *desktopLink
}

func (d *desktopHost) ForCall() (Provider, error) {
	var info struct {
		Tools       desktopTools
		Port        uint16
		Certificate []byte
		Token       string
		Voices      []string
	}
	b, err := os.ReadFile(d.file)
	if err != nil || json.Unmarshal(b, &info) != nil || info.Port == 0 || len(info.Token) != 64 {
		return nil, errors.New("desktop relay unavailable")
	}
	leaf, err := x509.ParseCertificate(info.Certificate)
	if err != nil || leaf.VerifyHostname("host.docker.internal") != nil {
		return nil, errors.New("invalid desktop identity")
	}
	roots := x509.NewCertPool()
	roots.AddCert(leaf)
	link := newDesktopLink("host.docker.internal:"+strconv.Itoa(int(info.Port)), info.Token, roots)
	link.tools = info.Tools
	for _, voice := range []string{"Tingting", "Meijia"} {
		if slices.Contains(info.Voices, voice) {
			link.voices = append(link.voices, voice)
		}
	}
	return &desktopCall{d.Client, link}, nil
}

func newDesktopLink(base, token string, roots *x509.CertPool) *desktopLink {
	identity := &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS13}
	// Share a connection only for read-only corrections in this call.
	// Retire it before the Mac relay's 5 s idle timeout.
	return &desktopLink{
		base: base, token: token, tls: identity, voices: []string{"alloy"},
		correction: &http.Transport{
			DialContext: dialDesktop, TLSClientConfig: identity,
			MaxIdleConnsPerHost: 1, IdleConnTimeout: 4750 * time.Millisecond,
		},
	}
}

func (d *desktopCall) DesktopVoices() []string { return d.link.voices }

func (d *desktopCall) CaptionASR() LiveASR {
	return LiveASR{ZipURL: "wss://" + d.link.base + "/v1/audio/stream", CorrectURL: "https://" + d.link.base + "/v1/audio/transcriptions",
		CorrectTimeout: 1800 * time.Millisecond, desktop: d.link, report: d.observed}
}

func (d *desktopCall) Respond(ctx context.Context, in Request, t Transcript, emit Publish) (Result, error) {
	in.desktop = d.link
	return d.Client.Respond(ctx, in, t, emit)
}

func (d *desktopCall) Speak(ctx context.Context, in Request, t Transcript, text string, emit Publish) (Result, error) {
	in.desktop = d.link
	return d.Client.Speak(ctx, in, t, text, emit)
}

// The desktop relay is local to the Docker host. A stalled first TCP
// connect can otherwise consume the entire recognition budget. Only a
// pre-TLS timeout is retried. These attempts precede any HTTP body.
func dialDesktop(ctx context.Context, network, addr string) (net.Conn, error) {
	dialer := net.Dialer{Timeout: 200 * time.Millisecond}
	// Keep at least 800 ms of the 1.8 s full-turn correction budget for
	// TLS and inference even if a local connect repeatedly stalls.
	const attempts = 5
	for attempt := 1; ; attempt++ {
		conn, err := dialer.DialContext(ctx, network, addr)
		var failure net.Error
		if attempt == attempts || ctx.Err() != nil || !errors.As(err, &failure) || !failure.Timeout() {
			return conn, err
		}
	}
}

func (d *desktopLink) do(r *http.Request) (*http.Response, error) {
	r.Header.Set("Authorization", "Bearer "+d.token)
	// Never send a gateway credential to the companion or follow a redirect.
	if r.URL.Path == "/v1/audio/transcriptions" {
		return d.correction.RoundTrip(r)
	}
	tr := &http.Transport{DialContext: dialDesktop, TLSClientConfig: d.tls, DisableKeepAlives: true}
	return tr.RoundTrip(r)
}

func (d *desktopLink) speech(ctx context.Context, voice, text string) ([]byte, int, error) {
	if !slices.Contains(d.voices, voice) || voice == "alloy" {
		return nil, 0, fail("tts", "unknown_voice")
	}
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	b, _ := json.Marshal(map[string]string{"voice": voice, "input": text})
	req, err := http.NewRequestWithContext(ctx, "POST", "https://"+d.base+"/v1/audio/speech", bytes.NewReader(b))
	if err != nil {
		return nil, 0, fail("tts", "configuration_missing")
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := d.do(req)
	if err != nil {
		return nil, 0, fail("tts", "unavailable")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil, 0, fail("tts", "synthesis_failed")
	}
	data, err := boundedBody(res.Body, "tts", maxWAV)
	if err != nil {
		return nil, 0, fail("tts", "read_failed")
	}
	return unpackWAV(ctx, data)
}
