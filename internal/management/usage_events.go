package management

import (
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/17-log/yue-workbench/internal/ledger"
	"github.com/17-log/yue-workbench/protocol"
)

const usageEventSchema = `
CREATE TABLE metering_nonces(
	source TEXT NOT NULL,nonce TEXT NOT NULL,expires INTEGER NOT NULL,PRIMARY KEY(source,nonce)
);
CREATE INDEX metering_nonce_expiry ON metering_nonces(expires);
CREATE TABLE metering_events(
	source TEXT NOT NULL,event_key TEXT NOT NULL,event_id TEXT NOT NULL,request TEXT NOT NULL REFERENCES usage_requests(id),
	digest TEXT NOT NULL,evidence_sha256 TEXT NOT NULL,result TEXT NOT NULL,received INTEGER NOT NULL,
	PRIMARY KEY(source,event_key),UNIQUE(source,event_id)
);
`

type certifiedUsage struct {
	Input     *int64 `json:"input_tokens_total"`
	Cached    *int64 `json:"input_cached_tokens"`
	Output    *int64 `json:"output_tokens_total"`
	Reasoning *int64 `json:"output_reasoning_tokens_subset"`
}

func (m *certifiedUsage) normalize() (*ledger.Usage, bool) {
	if m == nil || m.Input == nil || m.Cached == nil || m.Output == nil {
		return nil, false
	}
	u := &ledger.Usage{Input: *m.Input, Cached: *m.Cached, Output: *m.Output}
	if m.Reasoning != nil {
		u.Reasoning = *m.Reasoning
	}
	if !u.Valid() {
		return nil, false
	}
	return u, true
}

type usageEvent struct {
	ID              string          `json:"event_id"`
	SourceKey       string          `json:"source_event_key"`
	Request         string          `json:"request_id"`
	Attempt         string          `json:"provider_attempt_id"`
	Route           string          `json:"route_id"`
	State           string          `json:"state"`
	Observed        string          `json:"observed_at"`
	Adapter         string          `json:"normalization_version"`
	Usage           *certifiedUsage `json:"usage"`
	ProviderRequest *string         `json:"provider_request_id"`
	Evidence        string          `json:"evidence_sha256"`
}

type usageReceipt struct {
	Accepted  bool    `json:"accepted"`
	Duplicate bool    `json:"duplicate"`
	Request   string  `json:"request_id"`
	State     string  `json:"settlement_state"`
	Settled   *string `json:"settled_micro"`
}

func (s *Server) receiveUsageEvent(w http.ResponseWriter, r *http.Request) error {
	key, source := s.Config.MeteringKey, s.Config.MeteringSource
	scheme, provided, found := strings.Cut(r.Header.Get("Authorization"), " ")
	if key == "" || source == "" || !found || !strings.EqualFold(scheme, "Bearer") || provided == "" ||
		subtle.ConstantTimeCompare([]byte(protocol.SHA([]byte(key))), []byte(protocol.SHA([]byte(provided)))) != 1 {
		return unauth
	}
	now := time.Now()
	stamp, err := queryTime(r.Header.Get("X-Event-Timestamp"), time.Time{})
	nonce := r.Header.Get("X-Event-Nonce")
	if err != nil || !validUUID(nonce) || stamp.Before(now.Add(-5*time.Minute)) || stamp.After(now.Add(5*time.Minute)) {
		return fault{400, "USAGE_EVENT_TIME_INVALID", "请核对计量事件发送时间和随机编号"}
	}
	var q usageEvent
	if err = decode(w, r, &q); err != nil {
		return err
	}
	observed, err := queryTime(q.Observed, time.Time{})
	if err != nil || observed.IsZero() || observed.After(now.Add(5*time.Minute)) || !validUUID(q.ID) || !validUUID(q.Request) ||
		!validUUID(q.Attempt) || !bounded(q.SourceKey, 200) || q.Adapter != meteringVersion ||
		!protocol.IsSHA256(q.Evidence) || q.Evidence == strings.Repeat("0", 64) || (q.ProviderRequest != nil && !bounded(*q.ProviderRequest, 200)) {
		return invalid
	}
	if !validUUID(q.Route) {
		return notFound
	}
	usage, usageOK := q.Usage.normalize()
	switch q.State {
	case "final":
		if !usageOK {
			return fault{422, "USAGE_INVALID", "计量 token 字段缺失或集合关系不成立"}
		}
	case "unknown", "not_dispatched":
		if q.Usage != nil {
			return invalid
		}
	default:
		return invalid
	}
	ctx := r.Context()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s.dialect.Lock(ctx, tx, "metering-source", source); err != nil {
		return err
	}
	var tenant, route string
	if err = tx.QueryRowContext(ctx, "SELECT tenant,route FROM usage_requests WHERE id=$1 AND provider_attempt_id=$2",
		q.Request, q.Attempt).Scan(&tenant, &route); err != nil {
		return err
	}
	if q.Route != makeModelID(route) {
		return notFound
	}
	if err = s.dialect.Lock(ctx, tx, "tenant", tenant); err != nil {
		return err
	}
	res, err := tx.Exec(`INSERT INTO metering_nonces(source,nonce,expires) VALUES($1,$2,$3) ON CONFLICT DO NOTHING`,
		source, nonce, now.Add(10*time.Minute).Unix())
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return fault{409, "USAGE_EVENT_REPLAY", "请为每次传输使用新的随机编号"}
	}
	hash := protocol.SHA([]byte(j(q)))
	var previousDigest, previousResult string
	err = tx.QueryRowContext(ctx, "SELECT digest,result FROM metering_events WHERE source=$1 AND event_key=$2", source, q.SourceKey).
		Scan(&previousDigest, &previousResult)
	if err == nil {
		if hash != previousDigest {
			return conflict
		}
		var receipt usageReceipt
		if err = json.Unmarshal([]byte(previousResult), &receipt); err != nil {
			return err
		}
		receipt.Duplicate = true
		if err = tx.Commit(); err != nil {
			return err
		}
		respond(w, 200, receipt)
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var state string
	var created int64
	if err = tx.QueryRowContext(ctx, s.dialect.ForUpdate("SELECT state,created FROM usage_requests WHERE id=$1"), q.Request).Scan(&state, &created); err != nil {
		return err
	}
	if observed.Unix() < created {
		return invalid
	}
	book := s.Ledger()
	switch q.State {
	case "final":
		if state == "released" {
			return conflict
		}
		err = book.FinishInTx(ctx, tx, q.Request, usage, false, now)
	case "not_dispatched":
		if state != "reserved" && state != "released" {
			return conflict
		}
		err = book.FinishInTx(ctx, tx, q.Request, nil, true, now)
	case "unknown":
		err = book.MarkUnknown(ctx, tx, q.Request, now, true)
	}
	if errors.Is(err, ledger.ErrUsage) {
		return fault{422, "USAGE_INVALID", "计量状态或用量缺少可信依据"}
	}
	if errors.Is(err, ledger.ErrUsageConflict) {
		return fault{409, "USAGE_CONFLICT", "该请求已按另一份终止用量结算"}
	}
	if err != nil {
		return err
	}
	var settled sql.NullInt64
	if err = tx.QueryRowContext(ctx, "SELECT state,amount FROM usage_requests WHERE id=$1", q.Request).Scan(&state, &settled); err != nil {
		return err
	}
	receipt := usageReceipt{Accepted: true, Request: q.Request, State: state}
	if state == "reserved" || state == "dispatched" {
		receipt.State = "pending_usage"
	}
	if state == "settled" && settled.Valid {
		charged := amount(settled.Int64)
		receipt.Settled = &charged
	}
	res, err = tx.Exec(`INSERT INTO metering_events(source,event_key,event_id,request,digest,evidence_sha256,result,received)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8) ON CONFLICT DO NOTHING`, source, q.SourceKey, q.ID, q.Request, hash, q.Evidence, j(receipt), now.Unix())
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return conflict
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	respond(w, 200, receipt)
	return nil
}
