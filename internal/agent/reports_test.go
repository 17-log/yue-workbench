package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	syncatomic "sync/atomic"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

func TestTaskJournalReplaysTerminalReceiptAfterResponseLoss(t *testing.T) {
	var requests syncatomic.Int32
	mode := syncatomic.Int32{}
	bodies := make(chan []byte, 8)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		bodies <- data
		call := requests.Add(1)
		switch {
		case mode.Load() == 0:
			w.WriteHeader(http.StatusServiceUnavailable)
		case call == 4:
			// The server committed the event but the response body was lost.
			w.WriteHeader(http.StatusOK)
		default:
			var event protocol.TaskEventInput
			if err = json.Unmarshal(data, &event); err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			_ = json.NewEncoder(w).Encode(protocol.TaskEventReceipt{Accepted: true, Duplicate: call == 5, State: event.State, Sequence: event.Sequence})
		}
	}))
	defer s.Close()

	ctx := context.Background()
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "journal"), 0700); err != nil {
		t.Fatal(err)
	}
	task := protocol.Task{ID: uuid.NewString(), Action: "validate_sample", SupportCase: uuid.NewString(), Generation: 1, LastEventSequence: 2}
	finished := time.Now().Add(-time.Second)
	complete := protocol.Validation{Installed: "passed", Launch: "passed", Tools: "passed", Business: "passed"}
	record := taskRecord{ID: task.ID, Action: task.Action, Stage: "completed", Final: "succeeded", Finished: finished,
		FinalResult: &protocol.TaskEventResult{Validation: protocol.ValidationLayers{}.WithStatuses(complete)}}
	file := filepath.Join(dir, "journal", task.ID+".json")
	if err := writeJSON(file, &record); err != nil {
		t.Fatal(err)
	}
	makeAgent := func() *Agent {
		return &Agent{Dir: dir, State: State{Portal: s.URL}, Client: s.Client(), Output: io.Discard,
			Prompt: func(string) bool { t.Fatal("terminal replay attempted to execute the action again"); return false }}
	}
	if err := makeAgent().execute(ctx, task, Policy{}, protocol.Token()); err == nil {
		t.Fatal("unavailable server appeared to acknowledge the result")
	}
	if err := readJSON(file, &record); err != nil || record.PendingEvent == nil || record.PendingEvent.Sequence != 3 {
		t.Fatalf("unacknowledged report was not retained: %+v %v", record.PendingEvent, err)
	}
	first := append([]byte(nil), <-bodies...)
	original := *record.PendingEvent
	mode.Store(1)
	if err := makeAgent().execute(ctx, task, Policy{}, protocol.Token()); err != nil {
		t.Fatal(err)
	}
	for attempt := 2; attempt <= 5; attempt++ {
		if !bytes.Equal(first, <-bodies) {
			t.Fatalf("retry %d changed the event body", attempt)
		}
	}
	if err := readJSON(file, &record); err != nil || record.PendingEvent != nil || record.EventSequence != 3 {
		t.Fatalf("acknowledgement did not settle the journal: %+v %v", record, err)
	}
	record.PendingEvent = &original
	if err := writeJSON(file, &record); err != nil {
		t.Fatal(err)
	}
	task.Generation, task.LastEventSequence = 2, 7
	if err := makeAgent().execute(ctx, task, Policy{}, protocol.Token()); err != nil {
		t.Fatal(err)
	}
	var recovered protocol.TaskEventInput
	if err := json.Unmarshal(<-bodies, &recovered); err != nil || recovered.Sequence != 8 || recovered.Generation != 2 ||
		recovered.ID == original.ID || recovered.Occurred != original.Occurred || recovered.Result == nil || !recovered.Result.Validation.Basic().Passed() {
		t.Fatalf("new lease did not preserve the durable local result: %+v %v", recovered, err)
	}
}

func TestTaskReplayChecksManagedConfigurationAndTarget(t *testing.T) {
	posted := make(chan protocol.TaskEventInput, 6)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q protocol.TaskEventInput
		if err := json.NewDecoder(r.Body).Decode(&q); err != nil || r.Method != http.MethodPost {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		posted <- q
		_ = json.NewEncoder(w).Encode(protocol.TaskEventReceipt{Accepted: true, State: q.State, Sequence: q.Sequence})
	}))
	defer server.Close()

	ctx := t.Context()
	a := Agent{Dir: t.TempDir(), State: State{Tenant: uuid.NewString(), Device: uuid.NewString(), Member: uuid.NewString(), Portal: server.URL},
		Client: server.Client(), Output: io.Discard,
		Prompt: func(string) bool { t.Fatal("replay prompted to run the action again"); return false }}
	task := protocol.Task{ID: uuid.NewString(), Tenant: a.State.Tenant, Device: a.State.Device, Member: a.State.Member, Action: "apply_config",
		Generation: 1, Expires: time.Now().Add(time.Hour).Unix()}
	file := filepath.Join(a.Dir, "journal", task.ID+".json")
	for _, dir := range []string{a.codexHome(), filepath.Dir(file)} {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	path := filepath.Join(a.codexHome(), "config.toml")
	if err := os.WriteFile(path, []byte("model = 'enterprise'\n"), 0600); err != nil {
		t.Fatal(err)
	}
	outcome, err := a.collectTaskOutcome(task)
	if err != nil || outcome == nil || outcome.Config == "" {
		t.Fatalf("missing configuration evidence: %+v %v", outcome, err)
	}
	rec := taskRecord{ID: task.ID, Action: task.Action, Target: taskTarget(task), Final: "succeeded", Stage: "completed",
		Outcome: outcome, EventGeneration: 1, Finished: time.Now().UTC()}
	if err = writeJSON(file, &rec); err != nil {
		t.Fatal(err)
	}
	unrelated := []byte("model = 'enterprise'\n[mcp_servers.personal]\nenabled = false\n")
	if err = os.WriteFile(path, unrelated, 0600); err != nil {
		t.Fatal(err)
	}
	task.Generation, task.LastEventSequence = 2, 5
	if err = a.execute(ctx, task, Policy{}, protocol.Token()); err != nil {
		t.Fatal(err)
	}
	if q := <-posted; q.State != "succeeded" || q.Sequence != 6 || q.Generation != 2 {
		t.Fatalf("an unrelated setting prevented result recovery: %+v", q)
	}
	drift := bytes.Replace(unrelated, []byte("'enterprise'"), []byte("'changed-locally'"), 1)
	if err = os.WriteFile(path, drift, 0600); err != nil {
		t.Fatal(err)
	}
	task.Generation, task.LastEventSequence = 3, 6
	if err = a.execute(ctx, task, Policy{}, protocol.Token()); err != nil {
		t.Fatal(err)
	}
	q := <-posted
	if q.State != "failed" || q.Stage != "needs_support" || q.Error == nil || q.Error.Code != protocol.TaskOutcomeChanged {
		t.Fatalf("managed drift was reported as success: %+v", q)
	}
	if got, err := os.ReadFile(path); err != nil || !bytes.Equal(got, drift) {
		t.Fatalf("replay changed employee configuration: %v", err)
	}
	task.Generation++
	task.ExpectedDigest = protocol.OptionalString(protocol.SHA([]byte("different precondition")))
	if err = a.execute(ctx, task, Policy{}, protocol.Token()); err == nil || len(posted) != 0 {
		t.Fatalf("reused task identity replayed a different command: %v", err)
	}
}

func TestReconcileCommittedTaskReceipt(t *testing.T) {
	ctx := t.Context()
	task := protocol.Task{ID: uuid.NewString(), Device: uuid.NewString(), Tenant: uuid.NewString(), Member: uuid.NewString(),
		Action: "apply_config", Generation: 1}
	q := protocol.TaskEventInput{ID: uuid.NewString(), Sequence: 7, Generation: task.Generation, State: "succeeded", Stage: "completed",
		Occurred: protocol.WireTime(time.Now())}
	want, err := json.Marshal(q)
	if err != nil {
		t.Fatal(err)
	}
	requests := make(chan string, 6)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests <- r.Method
		switch r.Method {
		case http.MethodGet:
			_, _ = w.Write([]byte(`{"state":"succeeded"}`))
		case http.MethodPost:
			data, err := io.ReadAll(r.Body)
			if err != nil || !bytes.Equal(want, data) {
				w.WriteHeader(http.StatusConflict)
				return
			}
			_ = json.NewEncoder(w).Encode(protocol.TaskEventReceipt{Accepted: true, Duplicate: true, State: q.State, Sequence: q.Sequence})
		default:
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer server.Close()
	a := Agent{Dir: t.TempDir(), State: State{Device: task.Device, Tenant: task.Tenant, Member: task.Member, Portal: server.URL},
		Client: server.Client(), Output: io.Discard}
	file := filepath.Join(a.Dir, "journal", task.ID+".json")
	if err = os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		t.Fatal(err)
	}
	rec := taskRecord{ID: task.ID, Action: task.Action, Target: taskTarget(task), Final: q.State, Stage: q.Stage,
		EventGeneration: task.Generation, EventSequence: q.Sequence - 1, PendingEvent: &q}
	if err = writeJSON(file, rec); err != nil {
		t.Fatal(err)
	}
	if err = a.markTaskResult(task, &rec); err != nil {
		t.Fatal(err)
	}
	if err = a.reconcileTaskReceipt(ctx, protocol.Token()); err != nil {
		t.Fatal(err)
	}
	if len(requests) != 2 || <-requests != http.MethodGet || <-requests != http.MethodPost {
		t.Fatal("did not reconcile the existing final event")
	}
	if _, err = os.Stat(a.pendingResultFile()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("acknowledged marker was preserved: %v", err)
	}
	if err = readJSON(file, &rec); err != nil || rec.PendingEvent != nil || rec.EventSequence != q.Sequence || rec.Final != q.State {
		t.Fatalf("acknowledged event not stored: %+v %v", rec, err)
	}
}
