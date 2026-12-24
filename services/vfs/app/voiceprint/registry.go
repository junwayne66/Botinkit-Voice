// Package voiceprint owns the opted-in roster of one private desktop VFS.
// A display match never grants access to history, actions or other profiles.
package voiceprint

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"vfs.local/memory"
)

const Model = "campplus-53cab20ba8f2eb2f/192"
const format = "mac-desktop/voiceprints/1/" + Model
const MaxBody = 32 << 10

var uuid = regexp.MustCompile(`(?i)^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
var invalid = errors.New("invalid voice profile request")

type Request struct {
	UseMemory      bool      `json:"use_memory,omitempty"`
	Item           string    `json:"item,omitempty"`
	Selection      []string  `json:"selection"`
	OnlineName     bool      `json:"online_name,omitempty"`
	Op             string    `json:"op"`
	ID             string    `json:"id"`
	Name           string    `json:"name"`
	Intro          string    `json:"intro"`
	Consent        bool      `json:"consent"`
	Model          string    `json:"model"`
	Feature        []float32 `json:"feature"`
	Supplement     []float32 `json:"supplement"`
	Question       []float32 `json:"question"`
	DropSupplement bool      `json:"dropSupplement"`
	DropQuestion   bool      `json:"dropQuestion"`
}
type Summary struct {
	AutoMemory    bool   `json:"autoMemory,omitempty"`
	ID            string `json:"key"`
	Name          string `json:"name"`
	Intro         string `json:"intro"`
	HasSupplement bool   `json:"hasSupplement"`
	HasQuestion   bool   `json:"hasQuestion"`
}
type MemoryItem struct {
	ID   string `json:"id"`
	Text string `json:"text"`
}
type Response struct {
	Memories []MemoryItem `json:"memories,omitempty"`
	Profiles []Summary    `json:"profiles"`
	Enabled  bool         `json:"enabled"`
}
type profile struct {
	Personal                      *memory.Personal `json:",omitempty"`
	ID, Name, Intro               string
	Feature, Supplement, Question []float32
}

type invitation struct {
	until      time.Time
	selected   []string
	onlineName bool
	useMemory  bool
}

type Registry struct {
	writer   sync.Mutex
	mu       sync.Mutex
	path     string
	box      cipher.AEAD
	profiles []profile
	masks    []*regexp.Regexp
	pending  map[string]invitation
	version  uint64
}

func Open(path string, key []byte) (*Registry, error) {
	if len(key) != 32 {
		return nil, invalid
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	box, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	r := &Registry{path: path, box: box, pending: make(map[string]invitation)}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return r, nil
	}
	n := box.NonceSize()
	if err != nil || len(data) < n {
		return nil, invalid
	}
	plain, err := box.Open(nil, data[:n], data[n:], []byte(format))
	if err != nil || json.Unmarshal(plain, &r.profiles) != nil {
		return nil, invalid
	}
	r.masks = compileNameMasks(r.profiles)
	return r, nil
}

func (r *Registry) save(profiles []profile) error {
	if len(profiles) == 0 {
		return os.Remove(r.path)
	}
	data, err := json.Marshal(profiles)
	if err != nil {
		return err
	}
	nonce := make([]byte, r.box.NonceSize())
	if _, err = rand.Read(nonce); err != nil {
		return err
	}
	sealed := r.box.Seal(nonce, nonce, data, []byte(format))
	f, err := os.CreateTemp(filepath.Dir(r.path), ".enrollment-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err = f.Write(sealed); err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(f.Name(), r.path)
}

// Only metadata can be read back. The three enrollment vectors stay in VFS.
func (r *Registry) Manage(body []byte) (Response, error) {
	var q Request
	d := json.NewDecoder(bytes.NewReader(body))
	d.DisallowUnknownFields()
	if len(body) > MaxBody || !utf8.Valid(body) || d.Decode(&q) != nil || d.Decode(new(any)) != io.EOF {
		return Response{}, invalid
	}
	switch q.Op {
	case "list", "memories", "bind":
	default:
		r.writer.Lock()
		defer r.writer.Unlock()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if q.Op == "list" {
		list := make([]Summary, 0, len(r.profiles))
		for _, p := range r.profiles {
			list = append(list, Summary{ID: p.ID, Name: p.Name, Intro: p.Intro, HasSupplement: p.Supplement != nil, HasQuestion: p.Question != nil, AutoMemory: p.Personal != nil && p.Personal.Enabled})
		}
		return Response{Profiles: list}, nil
	}
	if !uuid.MatchString(q.ID) {
		return Response{}, invalid
	}
	if q.Op == "memories" {
		for _, p := range r.profiles {
			if p.ID != q.ID {
				continue
			}
			out := Response{}
			if p.Personal != nil {
				out.Enabled = p.Personal.Enabled
				for _, f := range p.Personal.Items {
					out.Memories = append(out.Memories, MemoryItem{f.ID, f.Value})
				}
			}
			return out, nil
		}
		return Response{}, invalid
	}
	if q.Op == "bind" {
		// Older desktop hosts used the whole roster. An explicit empty or
		// stale selection from the timeline client never widens to that roster.
		if q.Selection != nil {
			if !q.Consent || len(q.Selection) == 0 || len(q.Selection) > len(r.profiles) {
				return Response{}, invalid
			}
			for i, id := range q.Selection {
				if slices.Contains(q.Selection[:i], id) || !slices.ContainsFunc(r.profiles, func(p profile) bool { return p.ID == id }) {
					return Response{}, invalid
				}
			}
		}
		if len(r.profiles) == 0 {
			return Response{}, nil
		}
		now := time.Now()
		for id, entry := range r.pending {
			if !now.Before(entry.until) {
				delete(r.pending, id)
			}
		}
		if len(r.pending) >= 16 {
			return Response{}, invalid
		}
		r.pending[q.ID] = invitation{now.Add(time.Minute), q.Selection, q.OnlineName, q.UseMemory && q.Selection != nil}
		return Response{Enabled: true}, nil
	}
	next, err := update(r.profiles, q)
	if err != nil {
		return Response{}, err
	}
	r.mu.Unlock()
	err = r.save(next)
	r.mu.Lock()
	if err != nil {
		return Response{}, err
	}
	r.profiles = next
	r.masks = compileNameMasks(next)
	r.version++
	clear(r.pending)
	return Response{}, nil
}

func update(current []profile, q Request) ([]profile, error) {
	q.ID = strings.ToLower(q.ID)
	q.Name = strings.TrimSpace(q.Name)
	if q.Op == "create" || q.Op == "edit" {
		if q.Name == "" || utf8.RuneCountInString(q.Name) > 24 || strings.IndexFunc(q.Name, unicode.IsControl) >= 0 || utf8.RuneCountInString(q.Intro) > 300 {
			return nil, invalid
		}
	}
	if q.Op == "create" || q.Op == "supplement" || q.Op == "question" {
		if !q.Consent || q.Model != Model || !valid(q.Feature) {
			return nil, invalid
		}
	}
	i := slices.IndexFunc(current, func(p profile) bool { return p.ID == q.ID })
	next := slices.Clone(current)
	if q.Op == "create" {
		if i >= 0 || len(current) >= 14 || q.Supplement != nil && !valid(q.Supplement) || q.Question != nil && !valid(q.Question) {
			return nil, invalid
		}
		return append(next, profile{ID: q.ID, Name: q.Name, Intro: q.Intro, Feature: q.Feature, Supplement: q.Supplement, Question: q.Question}), nil
	}
	if i < 0 {
		return nil, invalid
	}
	p := &next[i]
	switch q.Op {
	case "memory":
		snapshot := memory.Personal{Enabled: q.Consent}
		if p.Personal != nil {
			snapshot.Items = p.Personal.Items
		}
		p.Personal = &snapshot
	case "forget":
		if p.Personal == nil {
			return nil, invalid
		}
		prev := *p.Personal
		index := slices.IndexFunc(prev.Items, func(item memory.Fact) bool { return item.ID == q.Item })
		if index < 0 {
			return nil, invalid
		}
		prev.Items = slices.Delete(slices.Clone(prev.Items), index, index+1)
		p.Personal = &prev
	case "edit":
		p.Name, p.Intro = q.Name, q.Intro
		if q.DropSupplement {
			p.Supplement = nil
		}
		if q.DropQuestion {
			p.Question = nil
		}
	case "remove":
		next = slices.Delete(next, i, i+1)
	case "supplement":
		p.Supplement = q.Feature
	case "question":
		p.Question = q.Feature
	default:
		return nil, invalid
	}
	return next, nil
}

// The signed native host reserves its random call ID via the private
// management channel before WSS. A browser-only ticket cannot opt in.
func (r *Registry) Claim(cid string) *Room {
	r.mu.Lock()
	defer r.mu.Unlock()
	binding := r.pending[cid]
	delete(r.pending, cid)
	if !time.Now().Before(binding.until) {
		return nil
	}
	return &Room{registry: r, version: r.version, tags: make(map[string]string), selected: binding.selected, onlineName: binding.onlineName, useMemory: binding.useMemory}
}

// MaskNames removes roster labels from discussion text, including names
// split by spaces or punctuation during transcription. It never matches audio.
func (r *Registry) MaskNames(text string) string {
	r.mu.Lock()
	masks := r.masks
	r.mu.Unlock()
	for _, pattern := range masks {
		text = pattern.ReplaceAllString(text, "某位成员")
	}
	return text
}

func compileNameMasks(profiles []profile) []*regexp.Regexp {
	var masks []*regexp.Regexp
	for _, p := range profiles {
		if p.Name == "" {
			continue
		}
		var parts []string
		for _, ch := range p.Name {
			if !unicode.IsSpace(ch) && !unicode.IsPunct(ch) {
				parts = append(parts, regexp.QuoteMeta(string(ch)))
			}
		}
		if len(parts) == 0 {
			parts = append(parts, regexp.QuoteMeta(p.Name))
		}
		pattern := regexp.MustCompile(`(?i)` + strings.Join(parts, `[\s\p{Z}\p{P}]*`))
		masks = append(masks, pattern)
	}
	return masks
}
