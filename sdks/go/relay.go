package vfs

import (
	"context"

	"github.com/gorilla/websocket"
)

// DialRelay opens a raw vfs.v1 upstream for a browser that owns the call state.
func DialRelay(ctx context.Context, endpoint, device string, ticket, cert []byte) (*websocket.Conn, error) {
	return Config{URL: endpoint, DeviceID: device}.DialRelay(ctx, ticket, cert)
}

// DialRelay pins the supplied public certificate without writing the ticket to disk.
// ServerName can identify the upstream behind a loopback port forward.
func (c Config) DialRelay(ctx context.Context, ticket, cert []byte) (*websocket.Conn, error) {
	if len(cert) == 0 {
		return nil, errConfig
	}
	return c.dialBytes(ctx, ticket, cert)
}
