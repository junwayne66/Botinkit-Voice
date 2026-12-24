//go:build cgo

// Package store serializes short transactions on a local SQLite connection.
// Public callers must never hold a transaction across a network operation.
package store

/*
#cgo LDFLAGS: -lsqlite3
#include <sqlite3.h>
#include <stdlib.h>
static int text_arg(sqlite3_stmt *s, int i, const char *p, int n) {
 return sqlite3_bind_text(s,i,p,n,SQLITE_TRANSIENT);
}
*/
import "C"
import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unsafe"
)

type DB struct {
	handle *C.sqlite3
	gate   chan struct{}
}
type Tx struct {
	handle   *C.sqlite3
	ctx      context.Context
	readOnly bool
}

func sqlErr(rc C.int) error { return fmt.Errorf("local storage: sqlite code %d", int(rc)) }

func Open(path string, create bool) (*DB, error) {
	if !filepath.IsAbs(path) || strings.ContainsRune(path, 0) {
		return nil, errors.New("absolute storage path required")
	}
	// macOS exposes temporary directories through /var -> /private/var.
	// Resolve the directory only. The database itself must never be a link.
	parent, err := filepath.EvalSymlinks(filepath.Dir(path))
	if err != nil {
		return nil, err
	}
	path = filepath.Join(parent, filepath.Base(path))
	if create {
		f, e := os.OpenFile(path, os.O_EXCL|os.O_CREATE|os.O_RDWR, 0600)
		if e == nil {
			if err := f.Close(); err != nil {
				return nil, err
			}
		} else if !os.IsExist(e) {
			return nil, e
		}
	}
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || (!create && info.Size() == 0) {
		return nil, errors.New("invalid or uninitialized private storage")
	}
	name := C.CString(path)
	defer C.free(unsafe.Pointer(name))
	d := &DB{gate: make(chan struct{}, 1)}
	rc := C.sqlite3_open_v2(name, &d.handle, C.SQLITE_OPEN_READWRITE|C.SQLITE_OPEN_FULLMUTEX|C.SQLITE_OPEN_NOFOLLOW, nil)
	if rc != C.SQLITE_OK {
		d.Close()
		return nil, sqlErr(rc)
	}
	C.sqlite3_busy_timeout(d.handle, 100)
	tx := Tx{handle: d.handle, ctx: context.Background()}
	mode, err := tx.Query("PRAGMA journal_mode=WAL")
	if err != nil || len(mode) != 1 || mode[0][0] != "wal" {
		d.Close()
		return nil, errors.New("local WAL unavailable")
	}
	for _, q := range []string{"PRAGMA synchronous=FULL", "PRAGMA foreign_keys=ON"} {
		if _, err = tx.Exec(q); err != nil {
			d.Close()
			return nil, err
		}
	}
	return d, nil
}
func (d *DB) Close() error {
	d.gate <- struct{}{}
	defer func() { <-d.gate }()
	if d.handle == nil {
		return nil
	}
	if rc := C.sqlite3_close(d.handle); rc != C.SQLITE_OK {
		return sqlErr(rc)
	}
	d.handle = nil
	return nil
}
func (d *DB) Read(ctx context.Context, fn func(*Tx) error) error  { return d.run(ctx, true, fn) }
func (d *DB) Write(ctx context.Context, fn func(*Tx) error) error { return d.run(ctx, false, fn) }
func (d *DB) run(ctx context.Context, readOnly bool, fn func(*Tx) error) error {
	select {
	case d.gate <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-d.gate }()
	if d.handle == nil {
		return errors.New("closed storage")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	wait := int64(100)
	if end, ok := ctx.Deadline(); ok {
		wait = min(wait, max(int64(0), time.Until(end).Milliseconds()))
	}
	C.sqlite3_busy_timeout(d.handle, C.int(wait))
	control := Tx{handle: d.handle, ctx: context.Background()}
	begin := "BEGIN IMMEDIATE"
	if readOnly {
		begin = "BEGIN"
	}
	if _, err := control.Exec(begin); err != nil {
		return err
	}
	tx := Tx{handle: d.handle, ctx: ctx, readOnly: readOnly}
	defer func() {
		tx.handle = nil
		if C.sqlite3_get_autocommit(d.handle) == 0 {
			_, _ = control.Exec("ROLLBACK")
		}
	}()
	if err := fn(&tx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := control.Exec("COMMIT")
	return err
}
func (t *Tx) prepare(q string, args []any) (*C.sqlite3_stmt, error) {
	if err := t.ctx.Err(); err != nil {
		return nil, err
	}
	if t.handle == nil {
		return nil, errors.New("transaction ended")
	}
	sql := C.CString(q)
	defer C.free(unsafe.Pointer(sql))
	var stmt *C.sqlite3_stmt
	var tail *C.char
	if rc := C.sqlite3_prepare_v2(t.handle, sql, -1, &stmt, &tail); rc != C.SQLITE_OK {
		return nil, sqlErr(rc)
	}
	if stmt == nil || strings.TrimSpace(C.GoString(tail)) != "" || int(C.sqlite3_bind_parameter_count(stmt)) != len(args) || t.readOnly && C.sqlite3_stmt_readonly(stmt) == 0 {
		C.sqlite3_finalize(stmt)
		return nil, errors.New("invalid statement or arguments")
	}
	for i, v := range args {
		k := C.int(i + 1)
		var rc C.int
		switch x := v.(type) {
		case string:
			s := C.CString(x)
			rc = C.text_arg(stmt, k, s, C.int(len(x)))
			C.free(unsafe.Pointer(s))
		case int:
			rc = C.sqlite3_bind_int64(stmt, k, C.sqlite3_int64(x))
		case int64:
			rc = C.sqlite3_bind_int64(stmt, k, C.sqlite3_int64(x))
		case bool:
			var b C.int
			if x {
				b = 1
			}
			rc = C.sqlite3_bind_int(stmt, k, b)
		case nil:
			rc = C.sqlite3_bind_null(stmt, k)
		default:
			C.sqlite3_finalize(stmt)
			return nil, errors.New("unsupported SQL argument")
		}
		if rc != C.SQLITE_OK {
			C.sqlite3_finalize(stmt)
			return nil, sqlErr(rc)
		}
	}
	return stmt, nil
}
func (t *Tx) Exec(q string, args ...any) (int64, error) {
	stmt, err := t.prepare(q, args)
	if err != nil {
		return 0, err
	}
	defer C.sqlite3_finalize(stmt)
	if rc := C.sqlite3_step(stmt); rc != C.SQLITE_DONE {
		return 0, sqlErr(rc)
	}
	return int64(C.sqlite3_changes(t.handle)), nil
}
func (t *Tx) Query(q string, args ...any) ([][]string, error) {
	stmt, err := t.prepare(q, args)
	if err != nil {
		return nil, err
	}
	defer C.sqlite3_finalize(stmt)
	cols := int(C.sqlite3_column_count(stmt))
	var rows [][]string
	for {
		if err := t.ctx.Err(); err != nil {
			return nil, err
		}
		switch rc := C.sqlite3_step(stmt); rc {
		case C.SQLITE_DONE:
			return rows, nil
		case C.SQLITE_ROW:
			row := make([]string, cols)
			for i := range row {
				p := C.sqlite3_column_text(stmt, C.int(i))
				if p != nil {
					row[i] = C.GoStringN((*C.char)(unsafe.Pointer(p)), C.sqlite3_column_bytes(stmt, C.int(i)))
				}
			}
			rows = append(rows, row)
		default:
			return nil, sqlErr(rc)
		}
	}
}
