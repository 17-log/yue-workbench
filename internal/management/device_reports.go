package management

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/17-log/yue-workbench/protocol"
)

const deviceReportSchema = `
ALTER TABLE devices ADD COLUMN heartbeat_sequence INTEGER NOT NULL DEFAULT 0;
ALTER TABLE devices ADD COLUMN heartbeat_fingerprint TEXT NOT NULL DEFAULT '';
ALTER TABLE devices ADD COLUMN heartbeat_observed_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE devices ADD COLUMN heartbeat_evidence TEXT NOT NULL DEFAULT '';
ALTER TABLE devices ADD COLUMN observed_config_digest TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN last_event_sequence INTEGER NOT NULL DEFAULT 0;
ALTER TABLE task_events ADD COLUMN sequence INTEGER NOT NULL DEFAULT 0;
ALTER TABLE task_events ADD COLUMN occurred_at TEXT NOT NULL DEFAULT '';
ALTER TABLE task_events ADD COLUMN fingerprint TEXT NOT NULL DEFAULT '';
ALTER TABLE task_events ADD COLUMN report TEXT NOT NULL DEFAULT '';
WITH numbered AS (
	SELECT rowid AS event_row,ROW_NUMBER() OVER(PARTITION BY task ORDER BY rowid) AS event_num FROM task_events
)
UPDATE task_events SET sequence=numbered.event_num FROM numbered WHERE task_events.rowid=numbered.event_row;
UPDATE tasks SET last_event_sequence=COALESCE((SELECT MAX(sequence) FROM task_events WHERE task=tasks.id),0);
CREATE UNIQUE INDEX task_events_sequence ON task_events(task,sequence);
CREATE INDEX task_events_id ON task_events(task,event_key);
`

var heartbeatConflict = fault{409, "HEARTBEAT_SEQUENCE_CONFLICT", "设备心跳序号或观测时间已变化"}

func readDeviceReport(w http.ResponseWriter, r *http.Request) (json.RawMessage, map[string]json.RawMessage, error) {
	var raw json.RawMessage
	var fields map[string]json.RawMessage
	if err := decode(w, r, &raw); err != nil {
		return nil, nil, err
	}
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return nil, nil, invalid
	}
	return raw, fields, nil
}

func decodeDeviceReport(raw json.RawMessage, value any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(value); err != nil {
		return invalid
	}
	return nil
}

func (s *Server) heartbeat(w http.ResponseWriter, r *http.Request, i Identity) error {
	raw, fields, err := readDeviceReport(w, r)
	if err != nil {
		return err
	}
	if fields["sequence"] == nil {
		return s.legacyHeartbeat(w, r, i, raw)
	}
	var q protocol.HeartbeatInput
	if len(fields) != 8 || decodeDeviceReport(raw, &q) != nil {
		return invalid
	}
	run, validRun := sampleRunHeader(r)
	if !validRun {
		return invalid
	}
	now := time.Now()
	observed, ok := protocol.ParseWireTime(q.Observed)
	if q.Sequence < 1 || q.Sequence == math.MaxInt64 || !ok || observed.After(now.Add(2*time.Minute)) ||
		utf8.RuneCountInString(q.Agent) > 100 || utf8.RuneCountInString(q.Build) > 100 || !q.Validation.Valid(observed) {
		return invalid
	}
	client, release, config := "", "", ""
	if q.Client != nil {
		client = *q.Client
		if utf8.RuneCountInString(client) > 100 {
			return invalid
		}
	}
	if q.Release != nil {
		release = *q.Release
		if !validUUID(release) {
			return invalid
		}
	}
	if q.Config != nil {
		config = *q.Config
		if !protocol.IsSHA256(config) {
			return invalid
		}
	}
	ctx := r.Context()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s.lockDevice(r, tx, i); err != nil {
		return err
	}
	var last, lastObserved int64
	var previous, previousAgent, previousClient, previousBuild, previousConfig string
	if err = tx.QueryRowContext(ctx, `SELECT heartbeat_sequence,heartbeat_fingerprint,heartbeat_observed_at,agent,client,build,observed_config_digest
		FROM devices WHERE id=$1`, i.Device).Scan(&last, &previous, &lastObserved, &previousAgent, &previousClient, &previousBuild, &previousConfig); err != nil {
		return err
	}
	w.Header().Set(protocol.HeartbeatSequenceHeader, strconv.FormatInt(last, 10))
	fingerprint := protocol.SHA([]byte(j(q)))
	if run != "" {
		fingerprint = protocol.SHA([]byte(j(q) + "\x00" + run))
	}
	if q.Sequence < last || (q.Sequence == last && previous != fingerprint) ||
		(q.Sequence > last && (observed.UnixMicro() < lastObserved || observed.Before(now.Add(-10*time.Minute)))) {
		return heartbeatConflict
	}
	if _, err = s.activeSigner(ctx, tx); err != nil {
		return err
	}
	if q.Sequence > last {
		usage, err := sampleUsage(ctx, tx, i.Tenant, i.Device, run)
		if err != nil {
			return err
		}
		if usage.Count == 0 {
			run = ""
		}
		if q.Agent == protocol.Version && q.Validation.Business.Status == "passed" && !usage.Ready() {
			q.Validation.Business = protocol.ValidationLayer{
				Status: "blocked", Evidence: "none", Error: protocol.OptionalString(protocol.SampleUsagePending),
			}
		}
		observedRelease, err := compatibleHeartbeatRelease(ctx, tx, i, q.Agent, q.Build, release)
		if err != nil {
			return err
		}
		release = observedRelease.ID
		verified := release != "" && client == protocol.Codex && q.Agent == protocol.Version && q.Validation.Basic().Passed() &&
			config != "" && usage.Model != "" && usage.Model == observedRelease.Model && usage.Price == observedRelease.Price
		if verified {
			price, priceErr := s.releaseModelPrice(ctx, tx, i.Tenant, observedRelease.Model)
			if priceErr != nil && !errors.Is(priceErr, releaseModelUnavailable) {
				return priceErr
			}
			verified = priceErr == nil && price.ID == observedRelease.Price
		}
		if err = updateHeartbeat(ctx, tx, i, now.Unix(), q.Agent, client, q.Build, release, q.Validation.Basic(), verified); err != nil {
			return err
		}
		if _, err = tx.ExecContext(ctx, `UPDATE devices SET heartbeat_sequence=$1,heartbeat_fingerprint=$2,
			heartbeat_observed_at=$3,heartbeat_evidence=$4,observed_config_digest=$5,observed_sample_run=$6 WHERE id=$7`,
			q.Sequence, fingerprint, observed.UnixMicro(), j(q.Validation), config, run, i.Device); err != nil {
			return err
		}
		if previousAgent != q.Agent || previousClient != client || previousConfig != config || q.Build != "" && previousBuild != q.Build {
			if err = pruneSkillDiscovery(ctx, tx, i.Device, now.Unix()); err != nil {
				return err
			}
		}
		if err = deploymentHeartbeat(ctx, tx, i, now, client, q, usage.Ready()); err != nil {
			return err
		}
		if verified {
			if err = s.finalizeRolloutForDevice(ctx, tx, w, i, i.Device, release); err != nil {
				return err
			}
		}
	}
	policy, _, err := s.devicePolicy(ctx, tx, i, now)
	if err != nil {
		return err
	}
	var pending int
	if err = tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks WHERE device=$1 AND expires>$2 AND cancel=0
		AND status IN ('queued','leased','running','waiting_user') AND
		(status<>'queued' OR rollout_id='' OR EXISTS(SELECT 1 FROM rollouts WHERE id=tasks.rollout_id AND state='active'))`,
		i.Device, now.Unix()).Scan(&pending); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	w.Header().Set(protocol.HeartbeatSequenceHeader, strconv.FormatInt(q.Sequence, 10))
	respond(w, 200, protocol.HeartbeatResult{ServerTime: protocol.WireTime(now), AfterSeconds: 60, Policy: policy.Revision, Pending: pending})
	return nil
}

func (s *Server) legacyHeartbeat(w http.ResponseWriter, r *http.Request, i Identity, raw json.RawMessage) error {
	var q struct {
		Version    string              `json:"agent_version"`
		Build      string              `json:"os_build,omitempty"`
		Release    string              `json:"observed_release_id,omitempty"`
		Client     string              `json:"client_version"`
		Validation protocol.Validation `json:"validation"`
	}
	if err := decodeDeviceReport(raw, &q); err != nil {
		return err
	}
	if q.Version == "" || len(q.Version) > 100 || len(q.Client) > 100 || (q.Build != "" && !bounded(q.Build, 100)) ||
		(q.Release != "" && !validUUID(q.Release)) || !q.Validation.Valid() {
		return invalid
	}
	ctx := r.Context()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s.lockDevice(r, tx, i); err != nil {
		return err
	}
	var sequence int64
	if err = tx.QueryRowContext(ctx, "SELECT heartbeat_sequence FROM devices WHERE id=$1", i.Device).Scan(&sequence); err != nil {
		return err
	}
	if sequence > 0 {
		return fault{409, "HEARTBEAT_PROTOCOL_REQUIRED", "已升级的设备需要发送带序号的心跳"}
	}
	if q.Version == protocol.Version && q.Validation.Business == "passed" {
		q.Validation.Business = "blocked"
	}
	release, err := compatibleHeartbeatRelease(ctx, tx, i, q.Version, q.Build, q.Release)
	if err != nil {
		return err
	}
	if err = updateHeartbeat(ctx, tx, i, time.Now().Unix(), q.Version, q.Client, q.Build, release.ID, q.Validation, false); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	respond(w, 200, map[string]string{"status": "ok"})
	return nil
}

func compatibleHeartbeatRelease(ctx context.Context, tx *sql.Tx, i Identity, agent, build, release string) (protocol.ReleaseManifest, error) {
	var manifest protocol.ReleaseManifest
	if release == "" {
		return protocol.ReleaseManifest{}, nil
	}
	var osName, arch, currentBuild string
	var raw []byte
	err := tx.QueryRowContext(ctx, `SELECT d.os,d.arch,d.build,r.manifest
		FROM devices d JOIN releases r ON r.id=d.applied_release AND r.tenant=d.tenant
		WHERE d.id=$1 AND d.tenant=$2 AND r.id=$3 AND r.state='approved'`,
		i.Device, i.Tenant, release).Scan(&osName, &arch, &currentBuild, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return protocol.ReleaseManifest{}, nil
	}
	if err != nil {
		return protocol.ReleaseManifest{}, err
	}
	if build != "" && build != currentBuild {
		return protocol.ReleaseManifest{}, nil
	}
	if err = json.Unmarshal(raw, &manifest); err != nil {
		return protocol.ReleaseManifest{}, err
	}
	if manifest.ID != release || !approvedEnvironment(manifest, osName, arch, currentBuild, agent) {
		return protocol.ReleaseManifest{}, nil
	}
	return manifest, nil
}

func updateHeartbeat(ctx context.Context, tx *sql.Tx, i Identity, now int64, agent, client, build, release string, validation protocol.Validation, verified bool) error {
	_, err := tx.ExecContext(ctx, `UPDATE devices SET heartbeat=$1,agent=$2,client=$3,validation=$4,
		build=CASE WHEN $5='' THEN build ELSE $5 END,
		observed_release=CASE WHEN applied_release=$6 AND $6<>'' AND (build=$5 OR $5='') THEN $6 ELSE '' END,
		release_verified_at=CASE WHEN applied_release=$6 AND $6<>'' AND $7 AND (build=$5 OR $5='')
			THEN CASE WHEN release_verified_at=0 THEN $1 ELSE release_verified_at END ELSE 0 END
		WHERE id=$8 AND revoked=0 AND expires>$1`, now, agent, client, j(validation), build, release, verified, i.Device)
	return err
}
