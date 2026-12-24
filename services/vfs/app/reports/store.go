package reports

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"time"

	"vfs.local/server/app/access"
	"vfs.local/server/app/actions"
)

const maxReport = 1 << 20

type Store struct {
	root, destination string
	retention         time.Duration
}

func New(dir, destination string, retention time.Duration) (*Store, error) {
	if !filepath.IsAbs(dir) || destination == "" || retention <= 0 {
		return nil, ErrInvalid
	}
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return nil, ErrInvalid
	}
	return &Store{root: dir, destination: destination, retention: retention}, nil
}

func (r *Store) Authorize(s access.Scope, refs []string, action string) error {
	if s.Require(action) != nil || !s.AllowsDestination(r.destination) {
		return access.ErrDenied
	}
	for _, ref := range refs {
		if !s.AllowsSource(ref) {
			return access.ErrDenied
		}
	}
	return nil
}

func (r *Store) authorizeTask(s access.Scope, t actions.Task, action string) error {
	if t.Destination != r.destination {
		return access.ErrDenied
	}
	return r.Authorize(s, t.Sources, action)
}

func reportID(op string) string { return "report-" + Digest([]byte(op)) }

// Publish saves the approved collection. A successful return requires readback.
func (r *Store) Publish(ctx context.Context, s access.Scope, t actions.Task, sources []Document) (actions.ReportRef, error) {
	doc := Report{ID: reportID(t.OperationID), Version: 1, OperationID: t.OperationID, IdempotencyKey: t.IdempotencyKey, ArgsDigest: t.ArgsDigest,
		Contract: t.Contract, Subject: s.Subject, Workspace: s.Workspace, Purpose: s.Purpose, Quarter: t.Args["quarter"],
		RetainUntil: time.Now().UTC().Add(r.retention), Sources: sources}
	if !doc.sourcesMatch(t.Sources) {
		return actions.ReportRef{}, ErrInvalid
	}
	doc.ContentSHA256 = doc.checksum()
	data, err := json.Marshal(doc)
	if err != nil || len(data) > maxReport {
		return actions.ReportRef{}, ErrInvalid
	}
	f, err := os.CreateTemp(r.root, ".report-")
	if err != nil {
		return actions.ReportRef{}, ErrEvidence
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err != nil || closeErr != nil {
		return actions.ReportRef{}, ErrEvidence
	}
	if err = r.authorizeTask(s, t, "task.execute"); err != nil {
		return actions.ReportRef{}, err
	}
	if err = ctx.Err(); err != nil {
		return actions.ReportRef{}, err
	}
	if t.CancelRequested {
		return actions.ReportRef{}, context.Canceled
	}
	// The final name is claimed atomically without replacing an existing original.
	err = os.Link(f.Name(), filepath.Join(r.root, doc.ID+".json"))
	if errors.Is(err, fs.ErrExist) {
		return r.Lookup(context.WithoutCancel(ctx), s, t)
	}
	if err != nil {
		return actions.ReportRef{}, ErrEvidence
	}
	dir, err := os.Open(r.root)
	if err != nil {
		return actions.ReportRef{}, ErrEvidence
	}
	err = dir.Sync()
	if closeErr := dir.Close(); err != nil || closeErr != nil {
		return actions.ReportRef{}, ErrEvidence
	}
	// Cancellation after publication still permits the bounded local readback.
	ref, err := r.Lookup(context.WithoutCancel(ctx), s, t)
	if err != nil {
		return actions.ReportRef{}, err
	}
	if ref.Digest != Digest(data) {
		return actions.ReportRef{}, ErrEvidence
	}
	return ref, nil
}

// Lookup reads by the original operation key. A missing original returns fs.ErrNotExist.
func (r *Store) Lookup(ctx context.Context, s access.Scope, t actions.Task) (actions.ReportRef, error) {
	if err := r.authorizeTask(s, t, "task.execute"); err != nil {
		return actions.ReportRef{}, err
	}
	if err := ctx.Err(); err != nil {
		return actions.ReportRef{}, err
	}
	_, ref, err := r.read(ctx, s, t)
	if err != nil {
		return actions.ReportRef{}, err
	}
	if err := r.Authorize(s, t.Sources, "task.execute"); err != nil {
		return actions.ReportRef{}, err
	}
	return ref, nil
}

// Reopen starts at the current ledger and verifies its committed reference.
func (r *Store) Reopen(ctx context.Context, l *actions.Ledger, s access.Scope, taskID string) (Report, error) {
	t, err := l.Get(ctx, s, taskID)
	if err != nil {
		return Report{}, err
	}
	if t.State != "succeeded" || t.Report == nil {
		return Report{}, ErrEvidence
	}
	if t.Destination != r.destination {
		return Report{}, access.ErrDenied
	}
	doc, ref, err := r.read(ctx, s, t)
	if err != nil || *t.Report != ref {
		return Report{}, ErrEvidence
	}
	if err := r.Authorize(s, t.Sources, "task.read"); err != nil {
		return Report{}, err
	}
	return doc, nil
}

func (r *Store) read(ctx context.Context, s access.Scope, t actions.Task) (Report, actions.ReportRef, error) {
	var empty actions.ReportRef
	id := reportID(t.OperationID)
	name := id + ".json"
	path := filepath.Join(r.root, name)
	fi, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return Report{}, empty, fs.ErrNotExist
	}
	if err != nil || !fi.Mode().IsRegular() || fi.Size() <= 0 || fi.Size() > maxReport {
		return Report{}, empty, ErrEvidence
	}
	f, err := os.Open(path)
	if err != nil {
		return Report{}, empty, ErrEvidence
	}
	defer f.Close()
	raw, err := io.ReadAll(io.LimitReader(f, maxReport+1))
	var report Report
	if err != nil || int64(len(raw)) != fi.Size() || json.Unmarshal(raw, &report) != nil || report.ID != id || report.Version != 1 ||
		report.OperationID != t.OperationID || report.ArgsDigest != t.ArgsDigest || report.Contract != t.Contract ||
		report.IdempotencyKey != "" && report.IdempotencyKey != t.IdempotencyKey ||
		report.Subject != s.Subject || report.Workspace != s.Workspace || report.Purpose != s.Purpose ||
		report.Quarter != t.Args["quarter"] || !time.Now().Before(report.RetainUntil) || !report.sourcesMatch(t.Sources) ||
		report.ContentSHA256 == "" || report.ContentSHA256 != report.checksum() {
		return Report{}, empty, ErrEvidence
	}
	if err := ctx.Err(); err != nil {
		return Report{}, empty, err
	}
	return report, actions.ReportRef{ReportID: id, Version: 1, Subject: s.Subject, Workspace: s.Workspace, OperationID: t.OperationID, Location: name, Size: fi.Size(), Digest: Digest(raw), Verified: true}, nil
}
