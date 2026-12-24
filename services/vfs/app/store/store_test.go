//go:build cgo

package store

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func TestTransactionsRestartAndCancel(t *testing.T) {
	path := filepath.Join(t.TempDir(), "test.db")
	ctx := context.Background()
	if db, err := Open(path, false); err == nil {
		db.Close()
		t.Fatal("recovery silently created storage")
	}
	db, err := Open(path, true)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	err = db.Write(ctx, func(tx *Tx) error {
		if _, err := tx.Exec("CREATE TABLE kv (k TEXT PRIMARY KEY,v INTEGER)"); err != nil {
			return err
		}
		_, err := tx.Exec("INSERT INTO kv VALUES(?,?)", "中文 ' ?", int64(42))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	stop := errors.New("abort")
	if err := db.Write(ctx, func(tx *Tx) error {
		if _, e := tx.Exec("DELETE FROM kv"); e != nil {
			return e
		}
		return stop
	}); !errors.Is(err, stop) {
		t.Fatal(err)
	}
	if err := db.Read(ctx, func(tx *Tx) error { _, e := tx.Exec("DELETE FROM kv"); return e }); err == nil {
		t.Fatal("read transaction wrote")
	}
	hold, release, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
	go func() { done <- db.Write(ctx, func(tx *Tx) error { close(hold); <-release; return nil }) }()
	<-hold
	wait, cancel := context.WithTimeout(ctx, 10*time.Millisecond)
	defer cancel()
	err = db.Write(wait, func(tx *Tx) error { return stop })
	close(release)
	if !errors.Is(err, context.DeadlineExceeded) || <-done != nil {
		t.Fatal(err)
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	other, err := Open(path, false)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if err := other.Read(ctx, func(tx *Tx) error {
		rows, e := tx.Query("SELECT v FROM kv WHERE k=?", "中文 ' ?")
		if e != nil || len(rows) != 1 || rows[0][0] != "42" {
			t.Fatal(rows, e)
		}
		for q, w := range map[string]string{"SELECT * FROM pragma_journal_mode": "wal", "SELECT * FROM pragma_synchronous": "2"} {
			rows, e = tx.Query(q)
			if e != nil || rows[0][0] != w {
				t.Fatal(q, rows, e)
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
