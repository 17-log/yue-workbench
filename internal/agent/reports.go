package agent

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"time"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

func (a *Agent) heartbeat(ctx context.Context, token string) (time.Duration, error) {
	client := a.version(ctx)
	config := a.sampleConfigDigest()
	requestHeaders := make(http.Header)
	sampleCurrent := client != "" && a.currentSample(config)
	if sampleCurrent {
		requestHeaders.Set(protocol.SampleRunHeader, a.State.Sample.Run)
		if a.sampleUsagePending() {
			a.confirmSampleUsage(ctx, token)
		}
	}
	document := a.State.DocumentSample
	documentCurrent := client != "" && document != nil && a.currentSkillSample(documentFixture, document.Proof, document.Path, config)
	if documentCurrent && document.VerifiedAt == "" {
		a.confirmDocumentUsage(ctx, token, document)
	}
	checks := a.State.Result
	evidence := a.State.Verification
	if !sampleCurrent && a.State.Sample.Run != "" {
		checks.Tools, checks.Business = "unknown", "unknown"
		evidence.ToolChain, evidence.Business = protocol.ValidationLayer{}, protocol.ValidationLayer{}
	}
	if client == "" {
		checks = protocol.Validation{}
	}
	_, build := platform()
	found, inventoryErr := a.scanManagedSkills()
	release := a.observedRelease(client, found)
	q := protocol.HeartbeatInput{
		Observed: protocol.WireTime(time.Now()), Agent: protocol.Version, Client: protocol.OptionalString(client), Build: build,
		Validation: evidence.WithStatuses(checks), Release: protocol.OptionalString(release), Config: protocol.OptionalString(config),
	}
	var receipt protocol.HeartbeatResult
	for attempt := 0; attempt < 2; attempt++ {
		if a.State.HeartbeatSequence >= math.MaxInt64-1 {
			return 0, errors.New("HEARTBEAT_SEQUENCE_INVALID")
		}
		q.Sequence = a.State.HeartbeatSequence + 1
		a.State.HeartbeatSequence = q.Sequence
		if err := a.save(); err != nil {
			return 0, err
		}
		var headers http.Header
		_, err := a.callReport(ctx, a.devicePath()+"/heartbeat", token, q, &receipt, &headers, requestHeaders)
		if err == nil {
			break
		}
		var response apiError
		last, parseErr := strconv.ParseInt(headers.Get(protocol.HeartbeatSequenceHeader), 10, 64)
		if attempt != 0 || !errors.As(err, &response) || response.Code != "HEARTBEAT_SEQUENCE_CONFLICT" || parseErr != nil || last < q.Sequence || last >= math.MaxInt64-1 {
			return 0, err
		}
		a.State.HeartbeatSequence = last
	}
	if _, ok := protocol.ParseWireTime(receipt.ServerTime); !ok || receipt.AfterSeconds < 30 || receipt.AfterSeconds > 180 || receipt.Policy < 1 || receipt.Pending < 0 {
		return 0, errors.New("HEARTBEAT_RECEIPT_INVALID")
	}
	if inventoryErr == nil {
		inventoryErr = a.reportInventory(ctx, token, found, client != "", sampleCurrent, documentCurrent)
	}
	if inventoryErr != nil {
		fmt.Fprintln(a.Output, "本次未能上报安装清单")
	}
	return time.Duration(receipt.AfterSeconds) * time.Second, nil
}

// Reuse the original message on a missing response or a temporary server error.
func (a *Agent) callReport(ctx context.Context, path, token string, report, receipt any, headers *http.Header, requestHeaders ...http.Header) (int, error) {
	var status int
	var err error
	for _, delay := range []time.Duration{0, 300 * time.Millisecond, time.Second} {
		if delay > 0 {
			timer := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				timer.Stop()
				return status, ctx.Err()
			case <-timer.C:
			}
		}
		status, err = a.callAccept(ctx, http.MethodPost, path, token, "application/json", report, receipt, headers, requestHeaders...)
		if err == nil || (status >= 300 && status < 500 && status != http.StatusTooManyRequests) {
			break
		}
	}
	return status, err
}

func (a *Agent) taskEvent(ctx context.Context, t protocol.Task, token, file string, rec *taskRecord, state, stage, code string) error {
	if rec.EventGeneration != t.Generation {
		rec.EventGeneration = t.Generation
		rec.EventSequence = t.LastEventSequence
		rec.PendingEvent = nil
	}
	if rec.PendingEvent == nil {
		occurred := time.Now()
		if state == rec.Final && !rec.Finished.IsZero() {
			occurred = rec.Finished
		}
		event := protocol.TaskEventInput{
			ID: uuid.NewString(), Sequence: rec.EventSequence + 1, Generation: t.Generation, State: state, Stage: stage,
			Occurred: protocol.WireTime(occurred), Error: protocol.EventError(code, t.ID),
		}
		if t.SupportCase != "" && t.Action == "validate_sample" && state == "succeeded" {
			event.Result = rec.FinalResult
			if event.Result == nil {
				event.Result = &protocol.TaskEventResult{Validation: a.State.Verification.WithStatuses(a.State.Result)}
			}
		}
		rec.PendingEvent = &event
		if err := writeJSON(file, rec); err != nil {
			return err
		}
	}
	pending := rec.PendingEvent
	if pending.State != state || pending.Stage != stage || pending.Generation != t.Generation ||
		(pending.Error == nil && code != "") || (pending.Error != nil && pending.Error.Code != code) {
		return errors.New("TASK_JOURNAL_CONFLICT")
	}
	if err := a.markTaskResult(t, rec); err != nil {
		return err
	}
	var receipt protocol.TaskEventReceipt
	status, err := a.callReport(ctx, "/api/v1/tasks/"+t.ID+"/events", token, pending, &receipt, nil)
	if err != nil {
		if t.SupportCase != "" && state == "succeeded" && status == http.StatusForbidden {
			rec.PendingEvent, rec.FinalResult = nil, nil
			rec.Final, rec.Stage, rec.Code, rec.Finished = "canceled", "canceled", "TASK_CANCELED", time.Now().UTC()
			return a.taskEvent(ctx, t, token, file, rec, rec.Final, rec.Stage, rec.Code)
		}
		return err
	}
	return a.storeTaskReceipt(file, rec, receipt)
}

func observedLayer(status, code string) protocol.ValidationLayer {
	result := protocol.ValidationLayer{Status: status, Evidence: "none", Error: protocol.OptionalString(code)}
	if status != "unknown" {
		result.VerifiedAt = protocol.OptionalString(protocol.WireTime(time.Now()))
		result.Evidence = "automatic"
	}
	return result
}
