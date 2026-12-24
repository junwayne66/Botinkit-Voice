package main

import (
	"bytes"
	"context"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"time"

	"github.com/gorilla/websocket"
	vfs "vfs.local/go"
)

type dockerHost struct {
	addr string
	run  func(context.Context, ...string) ([]byte, error)
}

// The Mac process owns the local management channel. The UI and container
// neither receive a Docker socket nor choose commands or container names.
func dockerVFS(ctx context.Context, args ...string) ([]byte, error) {
	argv := []string{"--context", "desktop-linux", "exec", "botinkit-voice-vfs-mac", "/vfs"}
	cli := os.Getenv("VOICE_DOCKER_BIN")
	if cli == "" {
		cli = "docker"
	}
	cmd := exec.CommandContext(ctx, cli, append(argv, args...)...)
	cmd.Stderr = io.Discard
	return cmd.Output()
}

func (d dockerHost) identity(ctx context.Context) ([]byte, string, error) {
	cert, err := d.run(ctx, "public-cert")
	block, rest := pem.Decode(cert)
	if err != nil || block == nil || block.Type != "CERTIFICATE" || len(rest) > 0 {
		return nil, "", errors.New("VFS identity unavailable")
	}
	leaf, err := x509.ParseCertificate(block.Bytes)
	if err != nil || len(leaf.IPAddresses) != 1 || !leaf.IPAddresses[0].IsPrivate() || leaf.IPAddresses[0].To4() == nil {
		return nil, "", errors.New("invalid VFS identity")
	}
	// TCP targets the host's mapped port. Verify TLS against the private SAN
	// advertised by the local container, using only its public certificate.
	return cert, leaf.IPAddresses[0].String(), nil
}

func (d dockerHost) discover(ctx context.Context) (string, *http.Client) {
	cert, name, err := d.identity(ctx)
	if err != nil {
		return "", nil
	}
	return "https://" + d.addr + "/ready", readyClientFor(cert, name)
}

func (d dockerHost) dial(ctx context.Context) (*websocket.Conn, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	cert, name, err := d.identity(ctx)
	if err != nil {
		return nil, err
	}
	c := vfs.Config{URL: "wss://" + d.addr + "/vfs", DeviceID: "mac-desktop", ServerName: name}
	token, err := d.run(ctx, "ticket", c.DeviceID)
	if err != nil {
		return nil, errors.New("VFS ticket unavailable")
	}
	return c.DialRelay(ctx, token, cert)
}

// Native-only IPC, never an HTTP endpoint of the browser relay. The
// management ticket is single-use and cannot start a conversation.
func (d dockerHost) manage(ctx context.Context, src io.Reader, dst io.Writer, channel string) error {
	const maxBytes = 32 << 10
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	failed := errors.New("VFS profile operation unavailable")
	data, err := io.ReadAll(io.LimitReader(src, maxBytes+1))
	if err != nil || len(data) == 0 || len(data) > maxBytes {
		return failed
	}
	cert, name, err := d.identity(ctx)
	if err != nil {
		return failed
	}
	client := readyClientFor(cert, name)
	token, err := d.run(ctx, "ticket", "mac-"+channel)
	if err != nil {
		return failed
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://"+d.addr+"/vfs/"+channel, bytes.NewReader(data))
	if err != nil {
		return failed
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+string(bytes.TrimSpace(token)))
	res, err := client.Do(req)
	if err != nil {
		return failed
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return failed
	}
	buf, err := io.ReadAll(io.LimitReader(res.Body, maxBytes+1))
	if err != nil || len(buf) > maxBytes {
		return failed
	}
	_, err = dst.Write(buf)
	return err
}
