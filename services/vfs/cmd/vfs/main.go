// Command vfs is the Go call-profile server. It is not started by the Python deployment.
package main

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"vfs.local/server/app/harness/tasks"
	"vfs.local/server/app/meeting"
	"vfs.local/server/app/model"
	"vfs.local/server/app/server"
	"vfs.local/server/app/session"
	"vfs.local/server/app/voiceprint"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "vfs:", err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 1 && args[0] == "version" {
		fmt.Println(server.Version)
		return nil
	}
	if len(args) == 0 {
		return errors.New("usage: vfs serve | ticket DEVICE | public-cert | health | ready | version")
	}
	dir := os.Getenv("VFS_RUNTIME_DIR")
	if !filepath.IsAbs(dir) {
		return errors.New("set a private absolute VFS_RUNTIME_DIR")
	}
	dir = filepath.Clean(dir)
	if len(args) == 1 && args[0] == "public-cert" {
		cert, err := publicCertificate(dir)
		if err != nil {
			return err
		}
		_, err = os.Stdout.Write(cert)
		return err
	}
	tickets := filepath.Join(dir, "admit")
	if args[0] == "ticket" && len(args) == 2 {
		out, err := os.Stdout.Stat()
		if err != nil || out.Mode()&os.ModeCharDevice != 0 {
			return errors.New("redirect ticket to a private file")
		}
		if err := server.EnsurePrivateDir(dir); err != nil {
			return err
		}
		token, err := server.Issue(args[1], tickets)
		if err != nil {
			return errors.New("ticket issuance failed")
		}
		_, err = fmt.Println(token)
		return err
	}
	host := os.Getenv("VFS_BIND")
	allowed, err := peers(host, os.Getenv("VFS_PEERS"))
	if err != nil {
		return err
	}
	addr := net.JoinHostPort(host, "38102")
	if len(args) != 1 {
		return errors.New("invalid command arguments")
	}
	switch args[0] {
	case "health", "ready":
		data, err := check(addr, dir, args[0] == "ready")
		if err != nil {
			return err
		}
		fmt.Println(string(data))
		return nil
	case "serve":
		return serve(addr, host, dir, tickets, allowed)
	}
	return errors.New("unknown command")
}

// The desktop host obtains only the listener's public certificate via docker exec.
func publicCertificate(dir string) ([]byte, error) {
	raw, err := os.ReadFile(filepath.Join(dir, "vfs.crt"))
	block, rest := pem.Decode(raw)
	if err != nil || block == nil || block.Type != "CERTIFICATE" || len(block.Headers) != 0 || len(rest) != 0 {
		return nil, errors.New("invalid public certificate")
	}
	cert, err := x509.ParseCertificate(block.Bytes)
	if err != nil {
		return nil, errors.New("invalid public certificate")
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert.Raw}), nil
}

func peers(host, raw string) ([]string, error) {
	allowed := append(strings.Split(raw, ","), host)
	for _, p := range allowed {
		ip, err := netip.ParseAddr(p)
		if err != nil || !ip.Is4() || !ip.IsPrivate() {
			return nil, errors.New("private IPv4 VFS_BIND and comma-separated VFS_PEERS required")
		}
	}
	return allowed, nil
}

// The listener and diagnostics remain available when a model route is incomplete.
func loadModel() *model.Client {
	path, configured := os.LookupEnv("VFS_CONFIG")
	if !configured {
		names := map[string]string{"asr": os.Getenv("MODEL_ASR"), "llm": os.Getenv("MODEL_LLM"), "tts": os.Getenv("MODEL_TTS")}
		keyFile := os.Getenv("VFS_CASCADE_KEY_FILE")
		if keyFile == "" {
			keyFile = "/run/secrets/cascade"
		}
		key, err := os.ReadFile(keyFile)
		if err != nil {
			key = nil
		}
		return model.Legacy(os.Getenv("MODEL_BASE"), names, string(key))
	}
	f, err := os.Open(path)
	if err != nil {
		return model.New(model.Config{}, nil)
	}
	defer f.Close()
	cfg, err := model.Decode(f)
	if err != nil {
		return model.New(model.Config{}, nil)
	}
	if keyFile, ok := os.LookupEnv("VFS_CASCADE_KEY_FILE"); ok {
		key, err := os.ReadFile(keyFile)
		if err != nil {
			key = nil
		}
		return model.NewWithGatewayKey(cfg, string(key))
	}
	return model.New(cfg, nil)
}

func captionProvider(c *model.Client) (model.SplitProvider, error) {
	if os.Getenv("VFS_MAC_LINK") == "1" {
		return c.WithDesktop("/run/mac/active.json"), nil
	}
	zip, post := os.Getenv("VFS_ZIP_WS"), os.Getenv("VFS_QWEN_POST")
	if zip == "" && post == "" {
		return c, nil
	}
	if zip == "" {
		return nil, errors.New("VFS_QWEN_POST requires VFS_ZIP_WS")
	}
	ms := 900
	if raw := os.Getenv("VFS_CORRECT_TIMEOUT_MS"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > 5000 {
			return nil, errors.New("VFS_CORRECT_TIMEOUT_MS must be 1..5000")
		}
		ms = n
	}
	return c.WithCaptions(model.LiveASR{ZipURL: zip, CorrectURL: post, CorrectTimeout: time.Duration(ms) * time.Millisecond})
}

func serve(addr, host, dir, tickets string, allowed []string) error {
	client, err := captionProvider(loadModel())
	if err != nil {
		return err
	}
	if err := server.EnsurePrivateDir(dir); err != nil {
		return err
	}
	if err := server.EnsurePrivateDir(tickets); err != nil {
		return err
	}
	// Acquire the address before creating a new ephemeral certificate.
	ln, err := net.Listen("tcp4", addr)
	if err != nil {
		return errors.New("listener unavailable")
	}
	defer ln.Close()
	cert, err := server.Certificate(host, dir)
	if err != nil {
		return errors.New("TLS initialization failed")
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var handler http.Handler = server.New(allowed, tickets, client)
	if os.Getenv("VFS_MAC_LINK") == "1" {
		var profiles *voiceprint.Registry
		var records *meeting.Book
		if os.Getenv("VFS_MAC_PROFILES") == "1" {
			key, readErr := os.ReadFile("/run/voiceprint-key/key")
			if readErr != nil {
				return errors.New("voiceprint key unavailable")
			}
			profiles, err = voiceprint.Open("/var/lib/vfs-voices/profiles.box", key)
			if err != nil {
				clear(key)
				return errors.New("voiceprint storage unavailable")
			}
			records, readErr = meeting.Open("/var/lib/vfs-voices/meetings-v1", key)
			clear(key)
			if readErr == nil {
				go records.Sweep(ctx)
			} else {
				fmt.Println("meeting history unavailable")
			}
		}
		var jobs *tasks.Queue
		if dir := os.Getenv("VFS_MAC_TASKS"); dir != "" {
			jobs, err = tasks.Open(dir)
			if err != nil {
				return errors.New("private task storage unavailable")
			}
			go jobs.Run(ctx)
		}
		handler = server.NewDesktop(allowed, tickets, client, desktopEvents(ctx), profiles, records, jobs)
	}
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout: 30 * time.Second, MaxHeaderBytes: 16384, ErrorLog: log.New(io.Discard, "", 0),
		BaseContext: func(net.Listener) context.Context { return ctx },
		TLSConfig:   &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{cert}}}
	go func() { <-ctx.Done(); _ = srv.Close() }()
	fmt.Println(server.Version, "listening")
	if err := srv.ServeTLS(ln, "", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return errors.New("server stopped")
	}
	return nil
}

func check(addr, dir string, ready bool) ([]byte, error) {
	pool := x509.NewCertPool()
	cert, err := os.ReadFile(filepath.Join(dir, "vfs.crt"))
	if err != nil || !pool.AppendCertsFromPEM(cert) {
		return nil, errors.New("missing service certificate")
	}
	path := "/health"
	if ready {
		path = "/ready"
	}
	c := &http.Client{Timeout: 4 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: pool}}, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	defer c.CloseIdleConnections()
	resp, err := c.Get("https://" + addr + path)
	if err != nil {
		return nil, errors.New("service unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, errors.New("service not ready")
	}
	return io.ReadAll(io.LimitReader(resp.Body, 1024))
}

// Queue only numeric, terminal milestones. The media path must never wait on
// Docker's log pipe. Do not retain an Event (it can contain a transcript).
func desktopEvents(ctx context.Context) session.Observer {
	type milestone struct {
		kind        string
		tool        string
		epoch       uint16
		revision    int
		rendered    int64
		interrupted bool
	}
	q := make(chan milestone, 32)
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case m := <-q:
				fmt.Printf("mac %s epoch=%d revision=%d rendered_ms=%d interrupted=%t%s\n", m.kind, m.epoch, m.revision, m.rendered, m.interrupted, m.tool)
			}
		}
	}()
	return func(e session.Event) {
		switch e.Kind {
		case "VoiceprintShort", "VoiceprintNear", "VoiceprintGuest",
			"VoiceprintMatch", "VoiceprintWeak", "VoiceprintUnknown", "VoiceprintTie", "VoiceprintQuestionWeak", "OnlineName", "OnlineNameUnknown",
			"SpeakerAligned", "SpeakerAlignmentMiss", "MeetingSaveFailed", "MeetingSaved",
			"FinalEvent", "CallEnded", "DeskWithheld", "DeskRecoveredEnd", "DeskOverlapDiscarded",
			"DesktopTaskAccepted", "DesktopTool", "DesktopAside", "DeskPublicDeclined", "DeskSuperseded", "DeskPublicAnswer":
		case "PlaybackPrefix":
			if !e.Final {
				return
			}
		default:
			return
		}
		m := milestone{kind: e.Kind, epoch: e.Epoch, revision: e.Revision, rendered: e.PlayedMS, interrupted: e.Reason == "interrupt"}
		if e.Kind == "DesktopTool" {
			m.tool = " tool=" + e.Method + " result=" + e.Reason
		}
		select {
		case q <- m:
		default:
		}
	}
}
