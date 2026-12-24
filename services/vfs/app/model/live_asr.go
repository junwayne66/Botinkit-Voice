package model

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"mime/multipart"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/gorilla/websocket"
)

// StreamHandshakeTimeout bounds the period before Stream can drain PCM.
const StreamHandshakeTimeout = 2 * time.Second

// LiveASR uses explicit loopback endpoints or the pinned Mac call relay.
// Neither receives a gateway key. Recognition never falls back to chat.
type LiveASR struct {
	desktop            *desktopLink
	report             func(string, string)
	ZipURL, CorrectURL string
	CorrectTimeout     time.Duration
}

func liveEndpoint(raw, scheme, path string) bool {
	u, err := url.Parse(raw)
	return err == nil && u.Hostname() == "127.0.0.1" && u.Port() != "" &&
		raw == scheme+"://127.0.0.1:"+u.Port()+path
}

// A stalled Mac upgrade can recover inside the original two-second lead
// buffer. No PCM leaves the channel before the WebSocket is established.
func (a LiveASR) openStream(ctx context.Context) (*websocket.Conn, error) {
	dialer := websocket.Dialer{HandshakeTimeout: StreamHandshakeTimeout}
	if a.desktop == nil {
		ws, _, err := dialer.DialContext(ctx, a.ZipURL, nil)
		return ws, err
	}
	budget, stop := context.WithTimeout(ctx, StreamHandshakeTimeout)
	defer stop()
	dialer.TLSClientConfig = a.desktop.tls
	dialer.NetDialContext = dialDesktop
	dialer.HandshakeTimeout = StreamHandshakeTimeout / 2
	headers := http.Header{"Authorization": []string{"Bearer " + a.desktop.token}}
	ws, response, err := dialer.DialContext(budget, a.ZipURL, headers)
	if err == nil || budget.Err() != nil {
		return ws, err
	}
	var network net.Error
	retry := errors.As(err, &network) && network.Timeout()
	if response != nil {
		response.Body.Close()
		retry = response.StatusCode == http.StatusBadGateway || response.StatusCode == http.StatusServiceUnavailable || response.StatusCode == http.StatusGatewayTimeout
	}
	if !retry {
		return nil, err
	}
	deadline, _ := budget.Deadline()
	dialer.HandshakeTimeout = time.Until(deadline)
	ws, _, err = dialer.DialContext(budget, a.ZipURL, headers)
	return ws, err
}

// Stream runs off the session loop. A snapshot replaces the prior text.
// Only closing frames requests a final. Canceling ctx drops the stream.
func (a LiveASR) Stream(ctx context.Context, frames <-chan []byte, partial func(string)) (finalText string, finalErr error) {
	if a.report != nil {
		defer func() {
			if errors.Is(finalErr, context.Canceled) {
				return
			}
			state := "verified"
			if finalErr != nil {
				_, state = Failure(finalErr)
			}
			a.report("asr", state)
		}()
	}
	if frames == nil || a.desktop == nil && !liveEndpoint(a.ZipURL, "ws", "/v1/audio/stream") {
		return "", fail("asr", "configuration_missing")
	}
	ws, err := a.openStream(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fail("asr", "unavailable")
	}
	defer ws.Close()
	stop := context.AfterFunc(ctx, func() { ws.Close() })
	defer stop()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	ws.SetReadLimit(64 << 10)
	messages := make(chan []byte)
	go func() {
		defer close(messages)
		for {
			kind, data, err := ws.ReadMessage()
			if err != nil || kind != websocket.TextMessage {
				return
			}
			select {
			case messages <- data:
			case <-ctx.Done():
				return
			}
		}
	}()
	for {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case frame, open := <-frames:
			if !open {
				frames = nil
				err = ws.WriteMessage(websocket.TextMessage, []byte("Done"))
			} else if len(frame) != 640 {
				return "", fail("asr", "invalid_pcm")
			} else {
				err = ws.WriteMessage(websocket.BinaryMessage, frame)
			}
			if err != nil {
				if ctx.Err() != nil {
					return "", ctx.Err()
				}
				return "", fail("asr", "write_failed")
			}
		case data, ok := <-messages:
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			if !ok {
				return "", fail("asr", "read_failed")
			}
			text, final, err := liveResult(data)
			if final == nil || *final && frames != nil {
				return "", fail("asr", "invalid_asr")
			}
			if *final {
				return text, err
			}
			if text != "" && partial != nil {
				partial(text)
			}
		}
	}
}

// Keep a non-punctuation boundary. Dropping a missing word would splice
// separate syllables into an apparently complete name or command.
var unknownToken = regexp.MustCompile(`(?i)(?:<unk>[\s\p{Z}]*)+`)

func liveResult(data []byte) (string, *bool, error) {
	var m struct {
		Text  *string
		Final *bool
		Error json.RawMessage
	}
	// An explicit blank is acoustic evidence. Missing or null is a protocol error.
	if !utf8.Valid(data) || json.Unmarshal(data, &m) != nil || len(m.Error) != 0 || m.Text == nil || len(*m.Text) > maxTextBytes {
		return "", nil, fail("asr", "invalid_asr")
	}
	text := strings.TrimSpace(*m.Text)
	if strings.Contains(text, "<") {
		text = unknownToken.ReplaceAllString(text, "□")
		if strings.Trim(text, "□ ") == "" {
			text = ""
		}
	}
	if text == "" {
		return "", m.Final, fail("asr", "empty_asr")
	}
	return text, m.Final, nil
}

var correctionClient = http.Client{
	Transport:     &http.Transport{MaxConnsPerHost: 8, IdleConnTimeout: 30 * time.Second},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// Correct transcribes one PCM snapshot. The caller determines whether it is final.
func (a LiveASR) Correct(ctx context.Context, pcm []byte) (string, error) {
	if a.desktop == nil && !liveEndpoint(a.CorrectURL, "http", "/v1/audio/transcriptions") {
		return "", fail("asr", "configuration_missing")
	}
	if len(pcm) == 0 || len(pcm)%2 != 0 || len(pcm) > 30*32000 {
		return "", fail("asr", "invalid_pcm")
	}
	if a.CorrectTimeout <= 0 {
		a.CorrectTimeout = time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, a.CorrectTimeout)
	defer cancel()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	file, err := form.CreateFormFile("file", "turn.wav")
	if err != nil {
		return "", fail("asr", "invalid_form")
	}
	file.Write(inputWAV(pcm))
	form.WriteField("model", "Qwen3-ASR-0.6B")
	form.WriteField("language", "zh")
	form.WriteField("response_format", "json")
	form.Close()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.CorrectURL, &body)
	if err != nil {
		return "", fail("asr", "configuration_missing")
	}
	req.Header.Set("Content-Type", form.FormDataContentType())
	var res *http.Response
	if a.desktop != nil {
		res, err = a.desktop.do(req)
	} else {
		res, err = correctionClient.Do(req)
	}
	if err != nil {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		return "", fail("asr", "unavailable")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return "", fail("asr", "http_failure")
	}
	data, err := boundedBody(res.Body, "asr", 64<<10)
	if ctx.Err() != nil {
		return "", ctx.Err()
	}
	if err != nil {
		return "", fail("asr", "read_failed")
	}
	text, _, err := liveResult(data)
	return text, err
}
