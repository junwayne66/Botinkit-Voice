// Package reports persists report originals and verifies their provenance on readback.
package reports

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"
	"unicode/utf8"
)

var (
	ErrInvalid  = errors.New("invalid tool input or document")
	ErrEvidence = errors.New("report evidence unavailable")
)

type Document struct {
	Ref     string `json:"ref"`
	Quarter string `json:"quarter"`
	Title   string `json:"title"`
	Text    string `json:"text"`
}

func (d Document) Valid(ref, quarter string) bool {
	return d.Ref == ref && d.Quarter == quarter && len(d.Title) <= 512 && len(d.Text) <= 32768 &&
		strings.TrimSpace(d.Title) != "" && strings.TrimSpace(d.Text) != "" && utf8.ValidString(d.Text) && utf8.ValidString(d.Title)
}

// Report stores a cited source collection. Its data never becomes an instruction.
// The original lives outside the ledger transaction.
type Report struct {
	ID             string     `json:"id"`
	Version        int64      `json:"version"`
	OperationID    string     `json:"operation_id"`
	IdempotencyKey string     `json:"idempotency_key,omitempty"`
	ArgsDigest     string     `json:"args_digest"`
	Contract       string     `json:"contract"`
	Subject        string     `json:"subject"`
	Workspace      string     `json:"workspace"`
	Purpose        string     `json:"purpose"`
	Quarter        string     `json:"quarter"`
	RetainUntil    time.Time  `json:"retain_until"`
	Sources        []Document `json:"sources"`
	ContentSHA256  string     `json:"content_sha256,omitempty"`
}

func (doc Report) sourcesMatch(refs []string) bool {
	if len(refs) == 0 || len(doc.Sources) != len(refs) {
		return false
	}
	for i, source := range doc.Sources {
		if !source.Valid(refs[i], doc.Quarter) {
			return false
		}
	}
	return true
}

// Recovery can precede the ledger commit of the original's byte digest.
func (doc Report) checksum() string {
	doc.ContentSHA256 = ""
	body, err := json.Marshal(doc)
	if err != nil {
		return ""
	}
	return Digest(body)
}

func Digest(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
