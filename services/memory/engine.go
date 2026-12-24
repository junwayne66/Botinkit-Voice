package memory

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

type runner func(context.Context, func(Tx) error) error
type Engine struct {
	read, write runner
	key         []byte
	now         func() time.Time
	windows     sync.Map // active *Window -> authorization partition
	readers     sync.Map // active *atomic.Bool -> authorization partition
}

type partition struct {
	Tx
	engine     *Engine
	name       string
	scope      Scope
	now        time.Time
	seq        int64
	invalidate bool
}

// New takes a dedicated SQLite database and a stable key from the host. The
// package owns its tables, never the host's connection lifetime or key storage.
func New[T Tx](db DB[T], key []byte) (*Engine, error) {
	if len(key) != 32 {
		return nil, ErrInvalid
	}
	e := &Engine{key: append([]byte(nil), key...), now: time.Now}
	e.read = func(ctx context.Context, f func(Tx) error) error {
		return db.Read(ctx, func(tx T) error { return f(tx) })
	}
	e.write = func(ctx context.Context, f func(Tx) error) error {
		return db.Write(ctx, func(tx T) error { return f(tx) })
	}
	err := e.write(context.Background(), func(tx Tx) error {
		for _, q := range []string{
			`CREATE TABLE IF NOT EXISTS m1_format (version INTEGER PRIMARY KEY, verifier TEXT NOT NULL)`,
			`CREATE TABLE IF NOT EXISTS m1_spaces (space TEXT PRIMARY KEY, epoch INTEGER NOT NULL, scope_version INTEGER NOT NULL, seq INTEGER NOT NULL)`,
			`CREATE TABLE IF NOT EXISTS m1_records (
    space TEXT NOT NULL, id TEXT NOT NULL, version INTEGER NOT NULL, state TEXT NOT NULL, protected INTEGER NOT NULL, hot INTEGER NOT NULL,
    written INTEGER NOT NULL, blob TEXT NOT NULL, PRIMARY KEY(space,id))`,
			`CREATE TABLE IF NOT EXISTS m1_words (space TEXT NOT NULL, token TEXT NOT NULL, id TEXT NOT NULL, PRIMARY KEY(space,token,id))`,
			`CREATE INDEX IF NOT EXISTS m1_word_ids ON m1_words(space,id)`,
			`CREATE TABLE IF NOT EXISTS m1_sources (space TEXT NOT NULL, source TEXT NOT NULL, id TEXT NOT NULL, PRIMARY KEY(space,source,id))`,
			`CREATE INDEX IF NOT EXISTS m1_source_ids ON m1_sources(space,id)`,
			`CREATE TABLE IF NOT EXISTS m1_revoked (space TEXT NOT NULL, source TEXT NOT NULL, PRIMARY KEY(space,source))`,
			`CREATE TABLE IF NOT EXISTS m1_requests (space TEXT NOT NULL, request TEXT NOT NULL, digest TEXT NOT NULL, PRIMARY KEY(space,request))`,
			`CREATE TABLE IF NOT EXISTS m1_cleanup (space TEXT NOT NULL, request TEXT NOT NULL, watermark INTEGER NOT NULL, PRIMARY KEY(space,request))`,
			`CREATE TABLE IF NOT EXISTS m1_turns (space TEXT NOT NULL, turn TEXT NOT NULL, revision INTEGER NOT NULL, PRIMARY KEY(space,turn))`,
			`CREATE TABLE IF NOT EXISTS m1_fact_keys (space TEXT NOT NULL, key_id TEXT NOT NULL, id TEXT NOT NULL, PRIMARY KEY(space,key_id))`,
		} {
			if _, err := tx.Exec(q); err != nil {
				return err
			}
		}
		verifier := e.tag("database-key", 1)
		rows, err := tx.Query("SELECT version,verifier FROM m1_format")
		if err != nil {
			return err
		}
		if len(rows) == 0 {
			_, err = tx.Exec("INSERT INTO m1_format(version,verifier) VALUES(2,?)", verifier)
			return err
		}
		if len(rows) != 1 || rows[0][1] != verifier {
			return ErrStorage
		}
		switch rows[0][0] {
		case "1":
			return e.upgrade(tx)
		case "2":
			return nil
		default:
			return ErrStorage
		}
	})
	if err != nil {
		return nil, ErrStorage
	}
	return e, nil
}

func (e *Engine) upgrade(tx Tx) error {
	rows, err := tx.Query("SELECT space,id,version,blob FROM m1_records WHERE state!='forgotten'")
	if err != nil {
		return err
	}
	for _, row := range rows {
		p := partition{Tx: tx, engine: e, name: row[0]}
		r, err := p.unseal(row[1], row[2], row[3])
		if err != nil {
			return err
		}
		for _, src := range r.Sources {
			if err := p.rememberRevision(src.SourceID, src.TurnID, src.Revision); err != nil {
				return err
			}
		}
		if r.Corrected {
			if err := p.bindPreference(r, r.Value); err != nil && err != ErrConflict {
				return err
			}
		}
	}
	_, err = tx.Exec("UPDATE m1_format SET version=2 WHERE version=1")
	return err
}

func (e *Engine) tag(parts ...any) string {
	h := hmac.New(sha256.New, e.key)
	if err := json.NewEncoder(h).Encode(parts); err != nil {
		panic(err)
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (p *partition) tag(kind string, v any) string { return p.engine.tag(kind, p.name, v) }

// AEAD protects the minimum evidence, not database metadata. Index terms,
// source roots and user identifiers are keyed per authorization partition.
func (p *partition) aead() cipher.AEAD {
	mac := hmac.New(sha256.New, p.engine.key)
	mac.Write([]byte("record-key/" + p.name))
	block, _ := aes.NewCipher(mac.Sum(nil))
	a, _ := cipher.NewGCM(block)
	return a
}

func (p *partition) seal(r record) (string, error) {
	a := p.aead()
	nonce := make([]byte, a.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return "", err
	}
	sealed := a.Seal(nonce, nonce, raw, []byte(r.ID+"/"+strconv.FormatInt(r.Version, 10)))
	return base64.RawStdEncoding.EncodeToString(sealed), nil
}

func (p *partition) unseal(id, version, blob string) (record, error) {
	a := p.aead()
	buf, err := base64.RawStdEncoding.DecodeString(blob)
	if err != nil || len(buf) < a.NonceSize() {
		return record{}, ErrStorage
	}
	data, err := a.Open(nil, buf[:a.NonceSize()], buf[a.NonceSize():], []byte(id+"/"+version))
	var r record
	if err != nil || json.Unmarshal(data, &r) != nil {
		return record{}, ErrStorage
	}
	return r, nil
}

func (e *Engine) within(ctx context.Context, s Scope, action string, change bool, fn func(*partition) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if !s.permits(action, e.now()) {
		return ErrDenied
	}
	name := e.tag("space", s.Subject, s.Workspace, s.Purpose)
	runner := e.read
	var invalidated atomic.Bool
	if change {
		runner = e.write
	} else {
		e.readers.Store(&invalidated, name)
		defer e.readers.Delete(&invalidated)
	}
	var invalidate bool
	err := runner(ctx, func(tx Tx) error {
		p := &partition{Tx: tx, engine: e, name: name, scope: s, now: e.now()}
		rows, err := tx.Query("SELECT epoch,scope_version,seq FROM m1_spaces WHERE space=?", name)
		if err != nil {
			return err
		}
		if len(rows) > 0 {
			epoch, err := strconv.ParseInt(rows[0][0], 10, 64)
			if err != nil {
				return err
			}
			v, err := strconv.ParseInt(rows[0][1], 10, 64)
			if err != nil {
				return err
			}
			if s.Version < v || epoch != s.AuthorityEpoch {
				return ErrDenied
			}
			p.invalidate = change && s.Version > v
			p.seq, err = strconv.ParseInt(rows[0][2], 10, 64)
			if err != nil {
				return err
			}
		}
		if change {
			if _, err = tx.Exec(`INSERT INTO m1_spaces(space,epoch,scope_version,seq) VALUES(?,?,?,0)
    ON CONFLICT(space) DO UPDATE SET scope_version=excluded.scope_version`, name, s.AuthorityEpoch, s.Version); err != nil {
				return err
			}
		}
		if err = fn(p); err != nil {
			return err
		}
		if !s.permits(action, e.now()) {
			return ErrDenied
		}
		invalidate = p.invalidate
		return ctx.Err()
	})
	if err == nil && invalidate {
		e.readers.Range(func(reader, space any) bool {
			if space == name {
				reader.(*atomic.Bool).Store(true)
			}
			return true
		})
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err == nil && !change {
		if !s.permits(action, e.now()) {
			return ErrDenied
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if invalidated.Load() {
			return ErrConflict
		}
	}
	switch err {
	case nil, ErrDenied, ErrConflict, ErrInvalid, ErrCapacity:
		return err
	default:
		return ErrStorage
	}
}

// Mutation keys and digests contain no transcript. A new request and its
// changes share one transaction; a replay must still pass current access.
func (p *partition) begin(kind, request string, body any) (bool, error) {
	key, digest := p.tag(kind, request), p.tag("input", body)
	rows, err := p.Query("SELECT digest FROM m1_requests WHERE space=? AND request=?", p.name, key)
	if err != nil {
		return false, err
	}
	if len(rows) > 0 {
		if rows[0][0] != digest {
			return false, ErrConflict
		}
		return false, nil
	}
	if _, err = p.Exec("INSERT INTO m1_requests(space,request,digest) VALUES(?,?,?)", p.name, key, digest); err != nil {
		return false, err
	}
	p.seq++
	_, err = p.Exec("UPDATE m1_spaces SET seq=? WHERE space=?", p.seq, p.name)
	return true, err
}
