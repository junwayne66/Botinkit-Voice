package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	vfs "vfs.local/go"
)

type hostControl map[string]any

type hostPeer struct {
	t *testing.T
	*websocket.Conn
	events map[string]hostControl
	cv     any
}

func startHostPeer(t *testing.T, cmd *exec.Cmd) func() *hostPeer {
	t.Helper()
	var cases struct {
		Replay struct{ Server map[string]hostControl }
	}
	raw, err := os.ReadFile("../../../../contracts/v1/cases/C01.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &cases); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	accepted := make(chan *websocket.Conn, 1)
	server := &httptest.Server{Listener: listener, Config: &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/vfs" || r.Header.Get("Authorization") != "Bearer synthetic-token" || r.Header.Get("Device-Id") != "synthetic-device" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		u := websocket.Upgrader{Subprotocols: []string{"vfs.v1"}}
		conn, err := u.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
		}
		accepted <- conn
	})}}
	server.StartTLS()
	t.Cleanup(server.Close)
	dir := t.TempDir()
	token := filepath.Join(dir, "token")
	ca := filepath.Join(dir, "ca.pem")
	writeHostFile(t, token, []byte("synthetic-token\n"))
	writeHostFile(t, ca, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: server.Certificate().Raw}))
	cmd.Env = append(cmd.Env, "VFS_URL=wss://"+listener.Addr().String()+"/vfs",
		"VFS_DEVICE_ID=synthetic-device", "VFS_TOKEN_FILE="+token, "VFS_CA_FILE="+ca)
	return func() *hostPeer {
		t.Helper()
		select {
		case conn := <-accepted:
			if conn == nil {
				t.Fatal("VFS host did not upgrade")
			}
			t.Cleanup(func() { conn.Close() })
			deadline := time.Now().Add(4 * time.Second)
			conn.SetReadDeadline(deadline)
			conn.SetWriteDeadline(deadline)
			p := &hostPeer{t: t, Conn: conn, events: cases.Replay.Server}
			p.event("hello")
			p.cv = p.read("conversation.start")["conversation_id"]
			p.event("started")
			p.read("input_audio.started")
			return p
		case <-time.After(4 * time.Second):
			t.Fatal("VFS host did not connect")
			return nil
		}
	}
}

func (p *hostPeer) event(name string) {
	p.t.Helper()
	e := p.events[name]
	if e["conversation_id"] != nil {
		e["conversation_id"] = p.cv
	}
	p.send(e)
}

func (p *hostPeer) send(e hostControl) {
	p.t.Helper()
	if err := p.WriteJSON(e); err != nil {
		p.t.Fatal(err)
	}
}

func (p *hostPeer) read(kind string) hostControl {
	p.t.Helper()
	var e hostControl
	if err := p.ReadJSON(&e); err != nil || e["type"] != kind {
		p.t.Fatalf("want %s, got %v (%v)", kind, e, err)
	}
	return e
}

func (p *hostPeer) audio(f vfs.Frame) {
	p.t.Helper()
	data, err := f.MarshalBinary()
	if err != nil {
		p.t.Fatal(err)
	}
	if err := p.WriteMessage(websocket.BinaryMessage, data); err != nil {
		p.t.Fatal(err)
	}
}

func (p *hostPeer) close(hangup bool) {
	p.t.Helper()
	if hangup {
		e := p.read("conversation.end")
		if e["reason"] != "hangup" || e["conversation_id"] != p.cv {
			p.t.Fatalf("unexpected hangup: %v", e)
		}
	}
	if _, _, err := p.ReadMessage(); !websocket.IsCloseError(err, websocket.CloseNormalClosure) {
		p.t.Fatalf("want normal WebSocket close, got %v", err)
	}
}

func writeHostFile(t *testing.T, path string, data []byte) {
	t.Helper()
	if err := os.WriteFile(path, data, 0600); err != nil {
		t.Fatal(err)
	}
}

func launchHost(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			cmd.Process.Kill()
			cmd.Wait()
		}
	})
}

func TestVFSHostFileLifecycle(t *testing.T) {
	for _, status := range []string{"completed", "cancelled"} {
		t.Run(status, func(t *testing.T) {
			dir := t.TempDir()
			src, dst := filepath.Join(dir, "in.wav"), filepath.Join(dir, "out.wav")
			pcm := []byte{1, 0, 2, 0}
			var wav bytes.Buffer
			wav.WriteString("RIFF")
			binary.Write(&wav, binary.LittleEndian, uint32(36+len(pcm)))
			wav.WriteString("WAVEfmt ")
			binary.Write(&wav, binary.LittleEndian, struct {
				Size               uint32
				Format, Channels   uint16
				Rate, ByteRate     uint32
				Alignment, BitSize uint16
			}{16, 1, 1, 16000, 32000, 2, 16})
			wav.WriteString("data")
			binary.Write(&wav, binary.LittleEndian, uint32(len(pcm)))
			wav.Write(pcm)
			writeHostFile(t, src, wav.Bytes())
			previous := []byte("previous output")
			writeHostFile(t, dst, previous)
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			cmd := vfsHostProcess(t, ctx, "cli", "-in", src, "-out", dst)
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			accept := startHostPeer(t, cmd)
			launchHost(t, cmd)
			p := accept()
			kind, raw, err := p.ReadMessage()
			f, parseErr := vfs.ParseFrame(raw)
			if err != nil || parseErr != nil || kind != websocket.BinaryMessage || f.Direction != vfs.Up ||
				f.Flags != vfs.Start|vfs.End || f.Epoch != 0 || f.Seq != 0 || f.TS != 0 || !bytes.Equal(f.PCM, pcm) {
				t.Fatalf("unexpected WAV uplink: %+v (%v, %v)", f, err, parseErr)
			}
			commit := p.read("input_audio_buffer.commit")
			p.event("reply")
			down := []byte{6, 0, 5, 0}
			p.audio(vfs.Frame{Direction: vfs.Down, Flags: vfs.Start | vfs.End, Epoch: 1, PCM: down})
			p.events["generation_done"]["status"] = status
			p.events["generation_done"]["server_event_seq"] = 3
			p.event("generation_done")
			p.event("reply")
			p.read("control.ack")
			if got, err := os.ReadFile(dst); err != nil || !bytes.Equal(got, previous) {
				t.Fatalf("destination changed before commit ACK: %q (%v)", got, err)
			}
			p.send(hostControl{"type": "control.ack", "ack_event_id": commit["event_id"], "result": "ok"})
			completed := status == "completed"
			p.close(completed)
			err = cmd.Wait()
			got, readErr := os.ReadFile(dst)
			if readErr != nil {
				t.Fatal(readErr)
			}
			if completed {
				if err != nil || len(got) != 44+len(down) || string(got[:4]) != "RIFF" ||
					binary.LittleEndian.Uint32(got[24:]) != 24000 || !bytes.Equal(got[44:], down) {
					t.Fatalf("unexpected completed WAV or exit: %q, %v, %s", got, err, &stderr)
				}
			} else if cmd.ProcessState.ExitCode() != 1 || !bytes.Equal(got, previous) ||
				!strings.Contains(stderr.String(), vfs.ErrCanceled.Error()) {
				t.Fatalf("cancel failed to preserve output: %q, %v, %s", got, err, &stderr)
			}
			files, err := filepath.Glob(filepath.Join(dir, ".vfs-*.wav"))
			if err != nil || len(files) != 0 {
				t.Fatalf("temporary WAV remains: %v (%v)", files, err)
			}
		})
	}
}

func TestVFSHostPipeLifecycle(t *testing.T) {
	for _, end := range []string{"eof", "signal", "broken-output"} {
		t.Run(end, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
			defer cancel()
			cmd := vfsHostProcess(t, ctx, "cli", "-pipe")
			var stderr bytes.Buffer
			cmd.Stderr = &stderr
			accept := startHostPeer(t, cmd)
			input, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			defer input.Close()
			reader, writer, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			defer writer.Close()
			cmd.Stdout = writer
			if end == "broken-output" {
				reader.Close()
			}
			launchHost(t, cmd)
			writer.Close()
			p := accept()
			p.event("reply")
			pcm := []byte{3, 0, 4, 0}
			frame := vfs.Frame{Direction: vfs.Down, Flags: vfs.Start | vfs.End, Epoch: 1, PCM: pcm}
			p.audio(frame)
			if end != "broken-output" {
				reader.SetReadDeadline(time.Now().Add(3 * time.Second))
				got := make([]byte, len(pcm))
				if _, err := io.ReadFull(reader, got); err != nil || !bytes.Equal(got, pcm) {
					t.Fatalf("unexpected pipe PCM: %v (%v)", got, err)
				}
			}
			switch end {
			case "eof":
				if err := cmd.Process.Signal(syscall.SIGUSR2); err != nil {
					t.Fatal(err)
				}
				e := p.read("response.cancel")
				if e["response_id"] != p.events["reply"]["response_id"] || e["epoch"] != float64(1) {
					t.Fatalf("interrupt targeted the wrong reply: %v", e)
				}
				p.audio(frame)
				p.event("reply")
				p.read("control.ack")
				input.Close()
			case "signal":
				if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
					t.Fatal(err)
				}
			}
			// Any playback acknowledgement would appear before this hangup.
			p.close(true)
			err = cmd.Wait()
			if end == "broken-output" {
				if cmd.ProcessState.ExitCode() != 1 || !strings.Contains(stderr.String(), "audio file or pipe I/O failed") {
					t.Fatalf("broken output exit: %v, %s", err, &stderr)
				}
			} else {
				extra, readErr := io.ReadAll(reader)
				if err != nil || readErr != nil || len(extra) != 0 {
					t.Fatalf("unexpected host exit or trailing PCM: %v, %v, %x, %s", err, readErr, extra, &stderr)
				}
			}
		})
	}
}
