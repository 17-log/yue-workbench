package management

import (
	"context"
	"database/sql"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/17-log/yue-workbench/protocol"
)

const maximumMemberDevices = 10
const memberDeviceSchema = `
ALTER TABLE members ADD COLUMN device_limit INTEGER NOT NULL DEFAULT 2 CHECK(device_limit BETWEEN 1 AND 10);
`

type memberDeviceQuota struct {
	Limit   int   `json:"device_limit"`
	Active  int   `json:"active_devices"`
	Maximum int   `json:"maximum_limit"`
	CanBind bool  `json:"can_bind"`
	Version int64 `json:"version"`
}

func deviceQuota(ctx context.Context, db queryer, tenant, member string, now time.Time, deployment sql.NullString) (memberDeviceQuota, error) {
	q := memberDeviceQuota{Maximum: maximumMemberDevices}
	var replacing bool
	err := db.QueryRowContext(ctx, `SELECT m.device_limit,m.record_version,
		(SELECT COUNT(*) FROM devices d WHERE d.tenant=m.tenant AND d.member=m.id AND d.revoked=0 AND d.expires>$3),
		EXISTS(SELECT 1 FROM deployment_attempts a JOIN devices d ON d.id=a.device AND d.tenant=a.tenant AND d.member=a.member
			WHERE a.id=$4 AND a.tenant=m.tenant AND a.member=m.id AND a.bound=0 AND d.revoked=0 AND d.expires>$3)
		FROM members m WHERE m.tenant=$1 AND m.id=$2 AND m.role IN ('admin','member','reviewer')`,
		tenant, member, now.Unix(), deployment).Scan(&q.Limit, &q.Version, &q.Active, &replacing)
	q.CanBind = q.Active < q.Limit || replacing
	return q, err
}

func (q memberDeviceQuota) bindingError() error {
	return fault{409, protocol.DeviceLimitReached, fmt.Sprintf("当前绑定 %d 台有效设备，上限 %d 台。请在我的设备撤销闲置设备，或联系企业管理员调整名额", q.Active, q.Limit)}
}

func (s *Server) ownDeviceQuota(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !deploymentParticipant(i) {
		return denied
	}
	var deployment sql.NullString
	if id := r.URL.Query().Get("authorization_id"); id != "" {
		if !validUUID(id) {
			return notFound
		}
		pending, err := s.pendingDeviceAuthorization(r.Context(), i, id)
		if err != nil {
			return err
		}
		deployment = pending.Deployment
	}
	q, err := deviceQuota(r.Context(), s.DB, i.Tenant, i.Member, time.Now(), deployment)
	if err != nil {
		return err
	}
	respond(w, 200, q)
	return nil
}

func (s *Server) memberDeviceLimit(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	id := r.PathValue("id")
	if !validUUID(id) {
		return notFound
	}
	q, err := deviceQuota(r.Context(), s.DB, i.Tenant, id, time.Now(), sql.NullString{})
	if err != nil {
		return err
	}
	respondMutation(w, 200, j(q))
	return nil
}

func (s *Server) updateMemberDeviceLimit(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	var input struct {
		Limit  int    `json:"device_limit"`
		Reason string `json:"reason"`
	}
	if err := decode(w, r, &input); err != nil {
		return err
	}
	input.Reason = strings.TrimSpace(input.Reason)
	if input.Limit < 1 || input.Limit > maximumMemberDevices || !bounded(input.Reason, 500) {
		return invalid
	}
	version, err := matchVersion(r)
	if err != nil {
		return err
	}
	id := r.PathValue("id")
	if !validUUID(id) {
		return notFound
	}
	return s.mutate(w, r, i, []any{input, version}, func(tx *sql.Tx) (any, error) {
		now := time.Now()
		q, err := deviceQuota(r.Context(), tx, i.Tenant, id, now, sql.NullString{})
		if err != nil {
			return nil, err
		}
		if version != q.Version {
			return nil, conflict
		}
		if input.Limit == q.Limit {
			return q, nil
		}
		if _, err = tx.ExecContext(r.Context(), "UPDATE members SET device_limit=$1,record_version=record_version+1 WHERE id=$2 AND tenant=$3",
			input.Limit, id, i.Tenant); err != nil {
			return nil, err
		}
		old := q.Limit
		q.Limit, q.Version, q.CanBind = input.Limit, q.Version+1, q.Active < input.Limit
		return q, auditMutation(tx, w, i, "member.device_limit", "member", id, input.Reason,
			auditField("device_limit", strconv.Itoa(old), strconv.Itoa(q.Limit)))
	})
}
