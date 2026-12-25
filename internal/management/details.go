package management

import (
	"net/http"
	"strconv"
	"time"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

const detailsSchema = `
ALTER TABLE task_events ADD COLUMN error_code TEXT NOT NULL DEFAULT '';
UPDATE task_events SET error_code=COALESCE((SELECT t.err FROM tasks t WHERE t.id=task_events.task AND t.generation=task_events.generation),'')
	WHERE state='failed';
`

func nullable(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func (s *Server) getDevice(w http.ResponseWriter, r *http.Request, i Identity) error {
	d, err := readDeviceRecord(s.DB.QueryRowContext(r.Context(), `SELECT `+deviceRecordColumns+`
		FROM devices d WHERE d.id=$1 AND d.tenant=$2 AND (d.member=$3 OR $4)`,
		r.PathValue("id"), i.Tenant, i.Member, i.Admin() || i.ReleaseOperator()))
	if err != nil {
		return err
	}
	view, err := d.contract(time.Now().Unix())
	if err != nil {
		return err
	}
	respondMutation(w, 200, j(view))
	return nil
}

func (s *Server) uploadStatus(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.ReleaseOperator() {
		if !i.SkillAuthor() {
			return denied
		}
		upload, err := readSkillUpload(r.Context(), s.DB, i.Tenant, r.PathValue("id"))
		if err != nil {
			return err
		}
		if upload.member != i.Member {
			return notFound
		}
		respond(w, 200, skillUploadResponse(upload))
		return nil
	}
	record, err := readArtifact(r.Context(), s.DB, i.Tenant, r.PathValue("id"))
	if err != nil {
		return err
	}
	if record.Creator != i.Member {
		return notFound
	}
	status := "verified"
	var artifact, code any = record.ID, nil
	switch {
	case record.Status == "revoked":
		status, artifact, code = "rejected", nil, "ARTIFACT_REVOKED"
	case record.Status == "quarantined" && record.UploadExpiry <= time.Now().Unix():
		status, artifact, code = "rejected", nil, "UPLOAD_EXPIRED"
	case record.Status == "quarantined":
		status, artifact = "verifying", nil
	}
	respond(w, 200, map[string]any{"upload_id": record.ID, "status": status, "artifact_id": artifact, "error_code": code})
	return nil
}

func (s *Server) taskDetail(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !validUUID(r.PathValue("id")) {
		return invalid
	}
	w.Header().Add("Vary", "Accept")
	view, err := taskByID(r.Context(), s.DB, i, r.PathValue("id"), legacyTaskAPI(r), time.Now().Unix())
	if err != nil {
		return err
	}
	respondMutation(w, 200, j(view))
	return nil
}

func (s *Server) taskEvents(w http.ResponseWriter, r *http.Request, i Identity) error {
	id := r.PathValue("id")
	var last int64
	if err := s.DB.QueryRowContext(r.Context(), `SELECT last_event_sequence FROM tasks WHERE id=$1 AND tenant=$2
		AND (($6<>'' AND device=$6 AND member=$3) OR ($6='' AND (member=$3 OR $4 OR ($5 AND release_id<>''))))`,
		id, i.Tenant, i.Member, i.Admin(), i.ReleaseOperator(), i.Device).Scan(&last); err != nil {
		return err
	}
	limit := 50
	since := int64(0)
	filter := r.URL.Query()
	if value := filter.Get("limit"); value != "" {
		n, err := strconv.Atoi(value)
		if err != nil || n < 1 || n > 100 {
			return invalid
		}
		limit = n
	}
	if value := filter.Get("cursor"); value != "" {
		n, err := strconv.ParseInt(value, 10, 64)
		if err != nil || n < 1 || value != strconv.FormatInt(n, 10) {
			return invalid
		}
		since = n
	}
	rows, err := s.DB.QueryContext(r.Context(), `SELECT rowid,sequence,event_key,state,stage,created,occurred_at,error_code FROM task_events WHERE task=$1 AND rowid>$2
		AND sequence<=$4
		ORDER BY rowid LIMIT $3`, id, since, limit+1, last)
	if err != nil {
		return err
	}
	defer rows.Close()
	items := make([]map[string]any, 0, limit)
	var next any
	for rows.Next() {
		var row, sequence, created int64
		var key, state, stage, occurred, code string
		if err = rows.Scan(&row, &sequence, &key, &state, &stage, &created, &occurred, &code); err != nil {
			return err
		}
		if len(items) == limit {
			next = strconv.FormatInt(since, 10)
			break
		}
		if parsed, err := uuid.Parse(key); err == nil {
			key = parsed.String()
		}
		if occurred == "" {
			occurred = at(created)
		}
		items = append(items, map[string]any{"event_id": key, "sequence": sequence, "state": state, "stage": stage,
			"occurred_at": occurred, "received_at": at(created), "error": taskFailure(code, id)})
		since = row
	}
	if err = rows.Err(); err != nil {
		return err
	}
	w.Header().Set(protocol.TaskEventSequenceHeader, strconv.FormatInt(last, 10))
	respond(w, 200, map[string]any{"items": items, "next_cursor": next, "has_more": next != nil})
	return nil
}
