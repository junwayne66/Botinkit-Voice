// Package server exposes the TLS-only VFS HTTP and WebSocket endpoints.
package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/netip"
	"strings"
	"sync/atomic"
	"time"
	"vfs.local/server/app/harness/tasks"
	"vfs.local/server/app/meeting"
	"vfs.local/server/app/voiceprint"

	"github.com/gorilla/websocket"
	"vfs.local/server/app/model"
	"vfs.local/server/app/session"
)

const (
	Version  = "vfs-go-1"
	protocol = "vfs.v1"
)

type server struct {
	peers     map[netip.Addr]bool
	ticketDir string
	provider  model.Provider
	observer  session.Observer
	policy    PolicyFactory
	calls     atomic.Int64
	voices    *voiceprint.Registry
	records   *meeting.Book
	jobs      *tasks.Queue
}

// New accepts the caller's complete allowlist, including any local peer.
func New(peers []string, ticketDir string, provider model.Provider) http.Handler {
	return NewWithObserver(peers, ticketDir, provider, nil)
}

// NewWithObserver adds a local evidence sink without exposing it over WSS.
func NewWithObserver(peers []string, ticketDir string, provider model.Provider, observer session.Observer) http.Handler {
	return NewWithPolicy(peers, ticketDir, provider, observer, nil)
}

// PolicyFactory resolves a fresh call binding after device admission.
// The authenticated device alone grants no user permissions.
type PolicyFactory func(context.Context, string) (session.PolicyOptions, error)

// NewWithPolicy enables R3 without changing the legacy call profile.
func NewWithPolicy(peers []string, ticketDir string, provider model.Provider, observer session.Observer, policy PolicyFactory) http.Handler {
	allowed := make(map[netip.Addr]bool, len(peers))
	for _, peer := range peers {
		if addr, err := netip.ParseAddr(peer); err == nil {
			allowed[addr.Unmap()] = true
		}
	}
	return &server{peers: allowed, ticketDir: ticketDir, provider: provider, observer: observer, policy: policy}
}

// Only the private single-household desktop deployment mounts this registry.
func NewDesktop(peers []string, ticketDir string, provider model.Provider, observer session.Observer, voices *voiceprint.Registry, records *meeting.Book, jobs *tasks.Queue) http.Handler {
	s := NewWithObserver(peers, ticketDir, provider, observer).(*server)
	s.voices, s.records, s.jobs = voices, records, jobs
	return s
}

func (s *server) manage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	scope := "mac-voiceprints"
	if r.URL.Path == "/vfs/meetings" {
		scope = "mac-meetings"
	} else if r.URL.Path == "/vfs/tasks" {
		scope = "mac-tasks"
	}
	auth := r.Header.Values("Authorization")
	if r.Method != http.MethodPost || len(r.Header.Values("Origin")) != 0 ||
		len(auth) != 1 || !strings.HasPrefix(auth[0], "Bearer ") ||
		!redeem(scope, strings.TrimPrefix(auth[0], "Bearer "), s.ticketDir) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, voiceprint.MaxBody))
	if err != nil {
		http.Error(w, "invalid request", http.StatusBadRequest)
		return
	}
	var data any
	if scope == "mac-tasks" {
		data, err = s.jobs.Manage(body)
	} else if scope == "mac-meetings" {
		data, err = s.records.Manage(body)
	} else {
		data, err = s.voices.Manage(body)
	}
	if err != nil {
		http.Error(w, "profile request failed", http.StatusBadRequest)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(data)
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	peer, err := netip.ParseAddrPort(r.RemoteAddr)
	if err != nil || !s.peers[peer.Addr().Unmap()] || r.TLS == nil {
		http.Error(w, "forbidden", http.StatusForbidden)
		return
	}
	if (s.jobs != nil && r.URL.RequestURI() == "/vfs/tasks") || (s.voices != nil && r.URL.RequestURI() == "/vfs/voiceprints") || (s.records != nil && r.URL.RequestURI() == "/vfs/meetings") {
		s.manage(w, r)
		return
	}
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	switch r.URL.RequestURI() {
	case "/health", "/ready":
		s.status(w, r.URL.Path == "/ready")
	case "/vfs":
		s.upgrade(w, r)
	default:
		http.Error(w, "not found", http.StatusNotFound)
	}
}

func (s *server) status(w http.ResponseWriter, ready bool) {
	code := http.StatusOK
	data := map[string]any{"version": Version, "calls": s.calls.Load()}
	if ready {
		ok, state := model.Status(s.provider)
		data["model"] = state
		if !ok {
			code = http.StatusServiceUnavailable
		}
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(data)
}

func (s *server) upgrade(w http.ResponseWriter, r *http.Request) {
	// Browsers terminate at the same-origin agent. It creates a new
	// device connection without Origin. Reject before spending a ticket.
	if len(r.Header.Values("Origin")) != 0 {
		http.Error(w, "device endpoint", http.StatusForbidden)
		return
	}
	protos := r.Header.Values("Sec-WebSocket-Protocol")
	if len(protos) != 1 || protos[0] != protocol || !websocket.IsWebSocketUpgrade(r) {
		http.Error(w, "protocol required", http.StatusBadRequest)
		return
	}
	ids := r.Header.Values("Device-Id")
	auth := r.Header.Values("Authorization")
	if len(ids) != 1 || ids[0] == "mac-voiceprints" || ids[0] == "mac-meetings" || ids[0] == "mac-tasks" || len(auth) != 1 || !strings.HasPrefix(auth[0], "Bearer ") || !redeem(ids[0], auth[0][len("Bearer "):], s.ticketDir) {
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	upgrader := websocket.Upgrader{Subprotocols: []string{protocol}, HandshakeTimeout: 3 * time.Second}
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		return
	}
	defer conn.Close()
	conn.SetReadLimit(4096)
	s.calls.Add(1)
	defer s.calls.Add(-1)
	// The private Mac bridge closes with the authenticated call. A desktop
	// reader still times out after 20 seconds without a client message.
	desktop := s.voices != nil && ids[0] == "mac-desktop" && s.policy == nil
	ctx := r.Context()
	if !desktop {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, session.DefaultCallLimit)
		defer cancel()
	}
	// Cancellation alone won't unblock a websocket read.
	stopClose := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stopClose()
	if s.policy != nil {
		options, err := s.policy(ctx, ids[0])
		if err != nil {
			return
		}
		session.RunWithPolicy(ctx, conn, s.provider, s.observer, options)
		return
	}
	provider := s.provider
	if scoped, ok := provider.(interface {
		ForCall() (model.Provider, error)
	}); ok {
		provider, err = scoped.ForCall()
		if err != nil {
			_ = conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(
				websocket.CloseTryAgainLater, "speech link unavailable"), time.Now().Add(time.Second))
			return
		}
	}
	if desktop {
		session.RunDesktop(ctx, conn, provider, s.observer, s.voices, s.records, s.jobs)
		return
	}
	session.RunWithObserver(ctx, conn, provider, s.observer)
}
