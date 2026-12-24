//go:build !cgo

package store

import (
	"context"
	"errors"
)

var errUnavailable = errors.New("persistent features require cgo and SQLite")

type DB struct{}
type Tx struct{}

func Open(string, bool) (*DB, error)                     { return nil, errUnavailable }
func (*DB) Close() error                                 { return errUnavailable }
func (*DB) Write(context.Context, func(*Tx) error) error { return errUnavailable }
func (*DB) Read(context.Context, func(*Tx) error) error  { return errUnavailable }
func (*Tx) Exec(string, ...any) (int64, error)           { return 0, errUnavailable }
func (*Tx) Query(string, ...any) ([][]string, error)     { return nil, errUnavailable }
