package delivery

import (
	"context"
	"time"

	"vfs.local/server/app/access"
	"vfs.local/server/app/actions"
	"vfs.local/server/app/store"
	"vfs.local/server/app/tools"
)

// Reopen takes only the public notification ID and the current trusted reader.
func (a *Adapter) Reopen(ctx context.Context, s access.Scope, notificationID string) (tools.Report, error) {
	if !s.Private || !s.AllowsDestination(s.Device) || s.Require("task.read") != nil {
		return tools.Report{}, actions.ErrDenied
	}
	taskID, err := a.taskForNotice(ctx, notificationID, s.Device)
	if err != nil {
		return tools.Report{}, err
	}
	n, err := a.ledger.Delivery(ctx, s, taskID)
	if err != nil {
		return tools.Report{}, err
	}
	if n.NotificationID != notificationID || n.Target != s.Device || (n.State != "submitted" && n.State != "displayed") {
		return tools.Report{}, actions.ErrDenied
	}
	if err := a.db.Write(ctx, func(tx *store.Tx) error {
		_, err := tx.Exec("UPDATE a4_entries SET clicked_at=? WHERE notice=? AND clicked_at=0", time.Now().UnixMilli(), notificationID)
		return err
	}); err != nil {
		return tools.Report{}, err
	}
	report, err := a.reports.Reopen(ctx, a.ledger, s, taskID)
	if err != nil {
		return tools.Report{}, err
	}
	err = a.db.Write(ctx, func(tx *store.Tx) error {
		_, err := tx.Exec("UPDATE a4_entries SET reopened_at=? WHERE notice=? AND reopened_at=0", time.Now().UnixMilli(), notificationID)
		return err
	})
	if err != nil {
		return tools.Report{}, err
	}
	return report, nil
}

func (a *Adapter) taskForNotice(ctx context.Context, notice, target string) (string, error) {
	var taskID string
	err := a.db.Read(ctx, func(tx *store.Tx) error {
		rows, err := tx.Query("SELECT task FROM a4_entries WHERE notice=? AND target=?", notice, target)
		if err != nil {
			return err
		}
		if len(rows) != 1 {
			return actions.ErrDenied
		}
		taskID = rows[0][0]
		return nil
	})
	return taskID, err
}
