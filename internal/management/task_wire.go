package management

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math/rand/v2"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/17-log/yue-workbench/protocol"
)

var taskProtocolRequired = fault{409, "TASK_PROTOCOL_REQUIRED", "此任务需要工作台部署器协议"}
var taskSchemaUnsupported = fault{422, "TASK_SCHEMA_UNSUPPORTED", "客户端未声明支持当前任务协议版本"}

type taskLeaseDispatch struct {
	payload      any
	lastSequence int64
}

func (s *Server) leaseTask(w http.ResponseWriter, r *http.Request, i Identity) error {
	w.Header().Add("Vary", "Accept")
	w.Header().Add("Vary", "User-Agent")
	legacy := r.ContentLength == 0 && r.Header.Get("Content-Type") == "" && legacyDeviceRequest(r)
	runtime := slices.ContainsFunc(strings.Split(r.Header.Get("Accept"), ","), func(media string) bool {
		return strings.TrimSpace(media) == protocol.RuntimeTaskMediaType
	})
	wait := 0
	if !legacy {
		var input struct {
			Wait     json.RawMessage `json:"wait_seconds"`
			Versions []int           `json:"supported_schema_versions"`
		}
		if err := decode(w, r, &input); err != nil {
			return err
		}
		if len(input.Versions) < 1 || len(input.Versions) > 10 {
			return invalid
		}
		seen := map[int]bool{}
		for _, version := range input.Versions {
			if version < 1 || seen[version] {
				return invalid
			}
			seen[version] = true
		}
		if !slices.Contains(input.Versions, protocol.TaskSchema) {
			return taskSchemaUnsupported
		}
		wait = 25
		if input.Wait != nil && (string(input.Wait) == "null" || json.Unmarshal(input.Wait, &wait) != nil || wait < 0 || wait > 25) {
			return invalid
		}
	}
	timeout := time.NewTimer(time.Duration(wait) * time.Second)
	defer timeout.Stop()
	for {
		lease, err := s.tryLease(r, i, legacy, runtime)
		if err != nil {
			return err
		}
		if lease != nil {
			w.Header().Set(protocol.TaskEventSequenceHeader, strconv.FormatInt(lease.lastSequence, 10))
			if _, fallback := lease.payload.(protocol.Lease); fallback && runtime {
				w.Header().Set("Content-Type", protocol.RuntimeTaskMediaType)
				w.WriteHeader(http.StatusOK)
				return json.NewEncoder(w).Encode(lease.payload)
			}
			respond(w, http.StatusOK, lease.payload)
			return nil
		}
		if wait == 0 {
			w.WriteHeader(http.StatusNoContent)
			return nil
		}
		poll := time.NewTimer(time.Duration(350+rand.IntN(301)) * time.Millisecond)
		select {
		case <-r.Context().Done():
			poll.Stop()
			return nil
		case <-timeout.C:
			poll.Stop()
			w.WriteHeader(http.StatusNoContent)
			return nil
		case <-poll.C:
		}
	}
}

func leaseCommand(ctx context.Context, tx *sql.Tx, i Identity, t protocol.Task, desired releaseRecord, skillID, stored string) (json.RawMessage, string, error) {
	if stored != "" {
		raw := json.RawMessage(stored)
		cmd, err := protocol.ParseTaskCommand(t.Action, raw)
		if err != nil {
			return nil, "", err
		}
		if t.Action == "remove_managed_skill" {
			return raw, *cmd.ExpectedDigest, nil
		}
		return raw, t.Digest, nil
	}
	var q map[string]any
	digest := t.Digest
	switch t.Action {
	case "apply_release":
		if t.Release != "" {
			q = map[string]any{"release_id": t.Release}
		}
	case "rollback_managed_state":
		if t.Release != "" {
			q = map[string]any{"target_release_id": t.Release, "scope": t.Scope}
		}
	case "install_skill":
		if skillID != "" {
			var previous sql.NullString
			err := tx.QueryRowContext(ctx, "SELECT digest FROM device_inventory_skills WHERE device=$1 AND skill=$2 AND present=1", i.Device, skillID).Scan(&previous)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return nil, "", err
			}
			q = map[string]any{"skill_version_id": t.Skill, "expected_current_digest": nullable(previous.String)}
		}
	case "remove_managed_skill":
		var raw []byte
		err := tx.QueryRowContext(ctx, `SELECT s.id,v.manifest FROM skill_versions v JOIN skills s ON s.id=v.skill
			WHERE v.id=$1 AND s.tenant=$2 AND v.state IN ('published','revoked')`, t.Skill, i.Tenant).Scan(&skillID, &raw)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, "", err
		}
		if err == nil {
			var m struct {
				Digest string `json:"archive_sha256"`
			}
			if err = json.Unmarshal(raw, &m); err != nil {
				return nil, "", err
			}
			digest = m.Digest
			q = map[string]any{"skill_id": skillID, "expected_current_digest": digest}
		}
	case "launch_client":
		q = map[string]any{"adapter_id": protocol.Adapter, "workspace_id": nil}
	case "collect_diagnostics":
		if t.SupportCase != "" {
			q = map[string]any{"support_case_id": t.SupportCase, "profile": t.Profile}
		}
	case "probe":
		if len(desired.manifest.Spec.Reports) > 0 {
			q = map[string]any{"compatibility_profile_id": desired.manifest.Spec.Reports[0], "run_paid_smoke_test": false}
		}
	}
	if q == nil {
		return nil, "", nil
	}
	raw, err := json.Marshal(q)
	if err == nil {
		_, err = protocol.ParseTaskCommand(t.Action, raw)
	}
	return raw, digest, err
}
