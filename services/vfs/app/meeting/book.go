// Package meeting holds only the opt-in, de-identified text of closed
// discussions. This store belongs to a single private Mac desktop.
package meeting

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"sync"
	"time"
	"unicode/utf8"
)

const retention = 72 * time.Hour
const maxEntries = 2048
const pageSize = 16

var denied = errors.New("discussion unavailable")
var uuid = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
var fileID = regexp.MustCompile(`^[a-f0-9]{32}\.box$`)

type Entry struct {
	Speaker string `json:"speaker"`
	AtMS    int64  `json:"at_ms"`
	Text    string `json:"text"`
	Revises int    `json:"revises,omitempty"`
}

type Record struct {
	StartMS int64
	EndMS   int64
	Partial bool
	Entries []Entry
	last    map[string]int
}

func New(start time.Time) *Record {
	return &Record{StartMS: start.UnixMilli(), last: make(map[string]int)}
}

// Renumber within this discussion. Never reuse the roster key or a
// participant number from a previous segment of the same call.
func (r *Record) Add(tag, text string, at time.Time, correction bool) {
	if text == "" {
		return
	}
	if len(text) > 3600 || len(r.Entries) >= maxEntries {
		r.Partial = true
		return
	}
	e := Entry{AtMS: at.UnixMilli(), Text: text, Speaker: "unknown"}
	if tag == "assistant" {
		e.Speaker = tag
	} else if len(tag) == 1 && tag[0] >= 'A' && tag[0] <= 'Z' {
		previous := r.last[tag]
		if previous > 0 {
			e.Speaker = r.Entries[previous-1].Speaker
			if correction {
				e.Revises = previous
			}
		} else {
			e.Speaker = string(rune('A' + len(r.last)))
		}
		r.last[tag] = len(r.Entries) + 1
	}
	r.Entries = append(r.Entries, e)
}

type Request struct {
	Op      string `json:"op"`
	ID      string `json:"id,omitempty"`
	Grant   string `json:"grant,omitempty"`
	Consent bool   `json:"consent,omitempty"`
	Offset  int    `json:"offset,omitempty"`
}
type Item struct {
	ID        string `json:"id"`
	StartMS   int64  `json:"start_ms"`
	EndMS     int64  `json:"end_ms"`
	ExpiresMS int64  `json:"expires_ms"`
	Count     int    `json:"count"`
	Partial   bool   `json:"partial,omitempty"`
	Read      string `json:"read"`
	Remove    string `json:"remove"`
}
type Response struct {
	Enabled  bool    `json:"enabled,omitempty"`
	Meetings []Item  `json:"meetings,omitempty"`
	Entries  []Entry `json:"entries,omitempty"`
	Next     int     `json:"next,omitempty"`
}

// The authenticated native channel owns consent and history access. WSS
// may redeem the call binding once, but cannot enumerate, read or delete.
type Book struct {
	mu      sync.Mutex
	dir     string
	box     cipher.AEAD
	now     func() time.Time
	pending map[string]time.Time
	items   map[string]Item
}

func Open(dir string, key []byte) (*Book, error) {
	if len(key) != 32 {
		return nil, denied
	}
	derive := hmac.New(sha256.New, key)
	derive.Write([]byte("mac-desktop/meeting-history/v1"))
	block, err := aes.NewCipher(derive.Sum(nil))
	if err != nil {
		return nil, err
	}
	box, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	b := &Book{dir: dir, box: box, now: time.Now, pending: make(map[string]time.Time), items: make(map[string]Item)}
	files, err := os.ReadDir(dir)
	if os.IsNotExist(err) {
		return b, nil
	}
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		if !f.Type().IsRegular() {
			continue
		}
		if ok, _ := filepath.Match(".pending-*", f.Name()); ok {
			if err = os.Remove(filepath.Join(dir, f.Name())); err != nil {
				return nil, err
			}
			continue
		}
		if !fileID.MatchString(f.Name()) {
			continue
		}
		id := f.Name()[:32]
		r, err := b.load(id)
		if err != nil {
			// Damaged ciphertext has no trustworthy embedded end time.
			// Keep it inaccessible, and keep sweeping the other meetings.
			if info, e := f.Info(); e == nil {
				b.items[id] = Item{ID: id, ExpiresMS: info.ModTime().Add(retention).UnixMilli()}
			}
			continue
		}
		b.index(id, r)
	}
	b.prune()
	return b, nil
}

func token() string {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		panic(err)
	}
	return hex.EncodeToString(raw[:])
}

func (b *Book) index(id string, r *Record) {
	b.items[id] = Item{ID: id, StartMS: r.StartMS, EndMS: r.EndMS, ExpiresMS: r.EndMS + retention.Milliseconds(),
		Count: len(r.Entries), Partial: r.Partial, Read: token(), Remove: token()}
}

func (b *Book) load(id string) (*Record, error) {
	raw, err := os.ReadFile(filepath.Join(b.dir, id+".box"))
	n := b.box.NonceSize()
	if err != nil || len(raw) < n {
		return nil, denied
	}
	data, err := b.box.Open(nil, raw[:n], raw[n:], []byte(id))
	if err != nil {
		return nil, denied
	}
	defer clear(data)
	var r Record
	if json.Unmarshal(data, &r) != nil {
		return nil, denied
	}
	return &r, nil
}

// Only complete discussions are persisted. An interrupted write leaves
// neither plaintext nor a readable record.
func (b *Book) Seal(r *Record, end time.Time) error {
	if r == nil || len(r.Entries) == 0 {
		return nil
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	r.EndMS = end.UnixMilli()
	if r.EndMS < r.StartMS || !b.now().Before(end.Add(retention)) {
		return denied
	}
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	defer clear(data)
	id := token()
	nonce := make([]byte, b.box.NonceSize())
	if _, err = rand.Read(nonce); err != nil {
		return err
	}
	sealed := b.box.Seal(nonce, nonce, data, []byte(id))
	if err = os.MkdirAll(b.dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(b.dir, ".pending-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(sealed); err == nil {
		err = f.Sync()
	}
	if closed := f.Close(); err == nil {
		err = closed
	}
	if err != nil {
		return err
	}
	if err = os.Rename(f.Name(), filepath.Join(b.dir, id+".box")); err != nil {
		return err
	}
	b.index(id, r)
	return nil
}

func (b *Book) Claim(id string) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	until := b.pending[id]
	delete(b.pending, id)
	return b.now().Before(until)
}

func (b *Book) remove(id string) error {
	if err := os.Remove(filepath.Join(b.dir, id+".box")); err != nil && !os.IsNotExist(err) {
		return err
	}
	delete(b.items, id)
	return nil
}

func (b *Book) prune() {
	now := b.now()
	for id, until := range b.pending {
		if !now.Before(until) {
			delete(b.pending, id)
		}
	}
	for id, h := range b.items {
		if now.UnixMilli() >= h.ExpiresMS {
			_ = b.remove(id)
		} // retry on each sweep; access also checks the deadline
	}
}

func (b *Book) Sweep(ctx context.Context) {
	timer := time.NewTicker(time.Minute)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			b.mu.Lock()
			b.prune()
			b.mu.Unlock()
		}
	}
}

func (b *Book) Manage(body []byte) (Response, error) {
	var q Request
	d := json.NewDecoder(bytes.NewReader(body))
	d.DisallowUnknownFields()
	if len(body) > 1024 || !utf8.Valid(body) || d.Decode(&q) != nil || d.Decode(new(any)) != io.EOF || q.Offset < 0 {
		return Response{}, denied
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.prune()
	switch q.Op {
	case "allow":
		if !uuid.MatchString(q.ID) || !q.Consent || len(b.pending) >= 16 {
			return Response{}, denied
		}
		b.pending[q.ID] = b.now().Add(time.Minute)
		return Response{Enabled: true}, nil
	case "list":
		var all []Item
		for _, m := range b.items {
			if m.Count > 0 && b.now().UnixMilli() < m.ExpiresMS {
				all = append(all, m)
			}
		}
		sort.Slice(all, func(i, j int) bool {
			if all[i].EndMS == all[j].EndMS {
				return all[i].ID < all[j].ID
			}
			return all[i].EndMS > all[j].EndMS
		})
		if q.Offset >= len(all) {
			return Response{}, nil
		}
		end := min(q.Offset+pageSize, len(all))
		res := Response{Meetings: all[q.Offset:end]}
		if end < len(all) {
			res.Next = end
		}
		return res, nil
	}
	h, ok := b.items[q.ID]
	if !ok || h.Count == 0 || b.now().UnixMilli() >= h.ExpiresMS {
		return Response{}, denied
	}
	if q.Op == "remove" && q.Grant == h.Remove {
		return Response{}, b.remove(h.ID)
	}
	if q.Op != "read" || q.Grant != h.Read || q.Offset >= h.Count {
		return Response{}, denied
	}
	r, err := b.load(h.ID)
	if err != nil || b.now().UnixMilli() >= h.ExpiresMS {
		return Response{}, denied
	}
	var out Response
	// IPC is deliberately limited to 32 KiB, including JSON escaping.
	size := 0
	for i, e := range r.Entries[q.Offset:] {
		data, _ := json.Marshal(e)
		if i >= pageSize || size+len(data) > 30<<10 {
			out.Next = q.Offset + i
			break
		}
		out.Entries = append(out.Entries, e)
		size += len(data)
	}
	return out, nil
}
