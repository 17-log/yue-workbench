package agent

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

type pendingTaskResult struct {
	ID, Tenant, Member, Device string
}

func (a *Agent) pendingResultFile() string {
	return filepath.Join(a.Dir, "journal", "pending-result.json")
}

func (a *Agent) markTaskResult(t protocol.Task, rec *taskRecord) error {
	if rec.Target == "" || t.Device == "" || rec.Final != rec.PendingEvent.State {
		return nil
	}
	return writeJSON(a.pendingResultFile(), pendingTaskResult{t.ID, t.Tenant, t.Member, t.Device})
}

func (a *Agent) clearPendingResult(id string) error {
	var p pendingTaskResult
	if err := readJSON(a.pendingResultFile(), &p); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	if p.ID != id {
		return nil
	}
	if err := os.Remove(a.pendingResultFile()); err != nil {
		return err
	}
	syncDirectory(filepath.Dir(a.pendingResultFile()))
	return nil
}

func (a *Agent) storeTaskReceipt(file string, rec *taskRecord, receipt protocol.TaskEventReceipt) error {
	pending := rec.PendingEvent
	if !receipt.Accepted || receipt.Sequence < pending.Sequence || (!receipt.Duplicate && receipt.State != pending.State) {
		return errors.New("TASK_EVENT_RECEIPT_INVALID")
	}
	rec.PendingEvent = nil
	rec.EventSequence = receipt.Sequence
	if err := writeJSON(file, rec); err != nil {
		return err
	}
	if rec.Final != "" && rec.Final == pending.State {
		return a.clearPendingResult(rec.ID)
	}
	return nil
}

// The server may commit a result even when the final reply never reaches the
// agent. A terminal task is no longer eligible for a lease. Reconcile that
// acknowledgement without changing the historical event or executing the task.
func (a *Agent) reconcileTaskReceipt(ctx context.Context, token string) error {
	var p pendingTaskResult
	if err := readJSON(a.pendingResultFile(), &p); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	id, err := uuid.Parse(p.ID)
	if err != nil || id.String() != p.ID {
		return errors.New("TASK_JOURNAL_CONFLICT")
	}
	if p.Tenant != a.State.Tenant || p.Member != a.State.Member || p.Device != a.State.Device {
		return nil
	}
	file := filepath.Join(a.Dir, "journal", p.ID+".json")
	var rec taskRecord
	if err = readJSON(file, &rec); err != nil {
		return err
	}
	if rec.ID != p.ID || rec.Target == "" {
		return errors.New("TASK_JOURNAL_CONFLICT")
	}
	if rec.PendingEvent == nil {
		return a.clearPendingResult(p.ID)
	}
	if rec.Final == "" || rec.PendingEvent.State != rec.Final || rec.PendingEvent.Generation != rec.EventGeneration {
		// A new lease may have replaced the previous attempt before it built
		// its final receipt. The local journal remains available for replay.
		return a.clearPendingResult(p.ID)
	}
	var task struct {
		State string `json:"state"`
	}
	path := "/api/v1/tasks/" + p.ID
	status, err := a.callAccept(ctx, http.MethodGet, path, token, protocol.LegacyDeviceMediaType, nil, &task, nil)
	if status == http.StatusNotFound {
		return a.clearPendingResult(p.ID)
	}
	if err != nil {
		return err
	}
	switch task.State {
	case "succeeded", "failed", "canceled", "expired":
		if task.State != rec.Final {
			return a.clearPendingResult(p.ID)
		}
	default:
		return nil
	}
	var receipt protocol.TaskEventReceipt
	status, err = a.callReport(ctx, path+"/events", token, rec.PendingEvent, &receipt, nil)
	if status == http.StatusConflict || status == http.StatusNotFound {
		return a.clearPendingResult(p.ID)
	}
	if err != nil {
		return err
	}
	if !receipt.Duplicate || receipt.State != task.State {
		return errors.New("TASK_EVENT_RECEIPT_INVALID")
	}
	if err = a.storeTaskReceipt(file, &rec, receipt); err != nil {
		return err
	}
	fmt.Fprintln(a.Output, "已核对服务端保存的任务回执。")
	return nil
}
