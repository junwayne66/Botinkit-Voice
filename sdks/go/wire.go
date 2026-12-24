package vfs

import (
	"context"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gorilla/websocket"
)

const protocol = "vfs.v1"

// Config holds paths, not a copy of the bearer token.
type Config struct {
	URL, DeviceID, TokenFile string
	CAFile, ServerName       string

	// OnInputSnapshot opts in to C01 captions when the peer supports them.
	// It runs on the call loop and must return promptly. Drafts are display-only.
	OnInputSnapshot func(InputSnapshot)
}

func FromEnv() Config {
	return Config{
		URL: os.Getenv("VFS_URL"), DeviceID: os.Getenv("VFS_DEVICE_ID"),
		TokenFile: os.Getenv("VFS_TOKEN_FILE"), CAFile: os.Getenv("VFS_CA_FILE"),
		ServerName: os.Getenv("VFS_SERVER_NAME"),
	}
}

var errConfig = errors.New("invalid WSS URL, device ID, token file or CA")

func (c Config) dial(ctx context.Context) (*websocket.Conn, error) {
	b, err := os.ReadFile(c.TokenFile)
	if err != nil {
		return nil, errConfig
	}
	var ca []byte
	if c.CAFile != "" {
		ca, err = os.ReadFile(c.CAFile)
		if err != nil || len(ca) == 0 {
			return nil, errConfig
		}
	}
	return c.dialBytes(ctx, b, ca)
}

func (c Config) dialBytes(ctx context.Context, b, ca []byte) (*websocket.Conn, error) {
	u, err := url.Parse(c.URL)
	if err != nil || u.Scheme != "wss" || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.RawPath != "" {
		return nil, errConfig
	}
	if u.Path == "" || u.Path == "/" {
		u.Path = "/vfs"
	}
	if u.Path != "/vfs" || strings.TrimSpace(c.DeviceID) == "" || strings.ContainsAny(c.DeviceID, "\r\n") {
		return nil, errConfig
	}
	conf := &tls.Config{ServerName: c.ServerName, MinVersion: tls.VersionTLS12}
	if ca != nil {
		conf.RootCAs = x509.NewCertPool()
		if !conf.RootCAs.AppendCertsFromPEM(ca) {
			return nil, errConfig
		}
	}
	token := strings.TrimSpace(string(b))
	if token == "" || strings.ContainsAny(token, " \r\n\t") {
		return nil, errConfig
	}
	h := http.Header{}
	h.Set("Device-Id", c.DeviceID)
	h.Set("Authorization", "Bearer "+token)
	d := websocket.Dialer{TLSClientConfig: conf, HandshakeTimeout: 10 * time.Second, Subprotocols: []string{protocol}}
	conn, resp, err := d.DialContext(ctx, u.String(), h)
	if err != nil {
		if resp != nil {
			resp.Body.Close()
			return nil, errors.New("VFS upgrade rejected, HTTP " + strconv.Itoa(resp.StatusCode))
		}
		var certErr *tls.CertificateVerificationError
		if errors.As(err, &certErr) {
			return nil, errors.New("TLS certificate verification failed")
		}
		return nil, errors.New("WSS connection failed")
	}
	if conn.Subprotocol() != protocol {
		conn.Close()
		return nil, ErrProtocol
	}
	conn.SetReadLimit(64 << 10)
	return conn, nil
}

type capabilities struct {
	Input struct {
		Codecs []string `json:"codecs"`
		Rates  []int    `json:"sample_rates"`
		Chunk  int      `json:"chunk_period_ms"`
	} `json:"input_audio"`
	Output struct {
		Codecs []string `json:"codecs"`
		Rate   int      `json:"sample_rate"`
	} `json:"output_audio"`
	Supports struct {
		InputSnapshots bool `json:"input_snapshots_v1"`
	} `json:"supports"`
	Modes    []string `json:"interaction_modes"`
	Required []string `json:"required"`
}

func (c capabilities) usable() bool {
	return slices.Contains(c.Input.Codecs, "pcm16") && slices.Contains(c.Input.Rates, 16000) &&
		c.Input.Chunk == 20 && slices.Contains(c.Output.Codecs, "pcm16") && c.Output.Rate == 24000 &&
		slices.Contains(c.Modes, "call") && len(c.Required) == 0
}

type event struct {
	Type           string       `json:"type"`
	Session        string       `json:"session_id"`
	Conversation   string       `json:"conversation_id"`
	Response       string       `json:"response_id"`
	Item           string       `json:"item_id"`
	Status         string       `json:"status"`
	Fatal          *bool        `json:"fatal"`
	AckEventID     string       `json:"ack_event_id"`
	Result         string       `json:"result"`
	Epoch          *uint16      `json:"epoch"`
	Seq            uint64       `json:"server_event_seq"`
	T              int64        `json:"t"`
	Cap            capabilities `json:"capabilities"`
	InputSnapshots bool         `json:"input_snapshots_v1"`
	snapshot       json.RawMessage
}

const (
	inputDelta = "conversation.item.input_audio_transcription.delta"
	inputFinal = "conversation.item.input_audio_transcription.completed"
)

type message struct {
	event
	frame *Frame
	err   error
}

func read(ctx context.Context, conn *websocket.Conn, out chan<- message) {
	defer close(out)
	for {
		kind, payload, err := conn.ReadMessage()
		if err != nil {
			return
		}
		var msg message
		if kind == websocket.BinaryMessage {
			f, err := ParseFrame(payload)
			msg.frame, msg.err = &f, err
		} else if json.Unmarshal(payload, &msg.event) != nil || msg.Type == "" {
			msg.err = ErrProtocol
		} else if msg.Type == inputDelta || msg.Type == inputFinal {
			msg.snapshot = payload
		}
		select {
		case <-ctx.Done():
			return
		case out <- msg:
		}
	}
}

type wire struct {
	conn                  *websocket.Conn
	origin                time.Time
	session, conversation string
	next, received        uint64
}

func newWire() (*wire, error) {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return nil, err
	}
	return &wire{origin: time.Now(), conversation: "cv-" + hex.EncodeToString(nonce[:])}, nil
}

func (w *wire) ms() int64 { return time.Since(w.origin).Milliseconds() }
func (w *wire) write(kind int, p []byte) error {
	w.conn.SetWriteDeadline(time.Now().Add(100 * time.Millisecond))
	if err := w.conn.WriteMessage(kind, p); err != nil {
		return ErrDisconnected
	}
	return nil
}

type fields map[string]any

func (w *wire) eventID() string { return "c-" + strconv.FormatUint(w.next, 10) }

func (w *wire) send(kind string, data fields) error {
	if data == nil {
		data = fields{}
	}
	w.next++
	data["type"] = kind
	data["event_id"] = w.eventID()
	data["ts_ms"] = w.ms()
	data["session_id"] = w.session
	data["conversation_id"] = w.conversation
	b, err := json.Marshal(data)
	if err != nil {
		return err
	}
	return w.write(websocket.TextMessage, b)
}
