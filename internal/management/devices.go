package management

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

const interval = 5

var challengePattern = regexp.MustCompile(`^[A-Za-z0-9_-]{43}$`)
var verifierPattern = regexp.MustCompile(`^[A-Za-z0-9._~-]{43,128}$`)

func (s *Server) beginDevice(w http.ResponseWriter, r *http.Request) error {
	var q struct {
		Alias          string `json:"device_alias"`
		OS             string `json:"os"`
		Build          string `json:"os_build"`
		Arch           string `json:"arch"`
		Agent          string `json:"agent_version"`
		DeploymentCode string `json:"deployment_code"`
		Challenge      string `json:"code_challenge"`
		Method         string `json:"code_challenge_method"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	q.Alias = strings.TrimSpace(q.Alias)
	if q.Alias == "" || len(q.Alias) > 120 || len(q.Build) > 100 || len(q.Agent) > 100 || q.Method != "S256" || !challengePattern.MatchString(q.Challenge) {
		return invalid
	}
	if q.OS != "windows" && q.OS != "macos" && q.OS != "linux" {
		return invalid
	}
	if q.Arch != "x64" && q.Arch != "arm64" {
		return invalid
	}
	depCode := r.Header.Get(protocol.DeploymentCodeHeader)
	if depCode == "" {
		depCode = strings.TrimSpace(q.DeploymentCode)
	}
	deployment, err := s.deploymentForAuthorization(r.Context(), depCode, q.OS, q.Arch, q.Build, q.Agent)
	if err != nil {
		return err
	}
	id, deviceCode, userCode := uuid.NewString(), protocol.Token(), strings.ToUpper(hex.EncodeToString(protocol.Random(4)))
	if _, err := s.DB.Exec("INSERT INTO authorizations(id,device_code,user_code,challenge,alias,os,build,arch,version,expires,deployment_attempt) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11)",
		id, protocol.SHA([]byte(deviceCode)), protocol.SHA([]byte(userCode)), q.Challenge, q.Alias, q.OS, q.Build, q.Arch, q.Agent, time.Now().Add(10*time.Minute).Unix(), deployment); err != nil {
		return err
	}
	respond(w, 201, protocol.DeviceAuthorization{ID: id, DeviceCode: deviceCode, UserCode: userCode, URL: s.Config.PublicURL + "/?authorize=" + id, Interval: interval, Expires: 600})
	return nil
}

type pendingDevice struct {
	Alias, OS, Arch  string
	Kind, ScopesJSON string
	Expires          int64
	Deployment       sql.NullString
}

func (s *Server) pendingDeviceAuthorization(ctx context.Context, i Identity, id string) (pendingDevice, error) {
	var device pendingDevice
	err := s.DB.QueryRowContext(ctx, `SELECT alias,os,arch,expires,deployment_attempt,kind,scopes_json FROM authorizations WHERE id=$1 AND state='pending' AND expires>$2
		AND (deployment_attempt IS NULL OR EXISTS(SELECT 1 FROM deployment_attempts WHERE id=authorizations.deployment_attempt AND tenant=$3 AND member=$4))`,
		id, time.Now().Unix(), i.Tenant, i.Member).Scan(&device.Alias, &device.OS, &device.Arch, &device.Expires, &device.Deployment, &device.Kind, &device.ScopesJSON)
	return device, err
}

func (s *Server) viewDeviceAuth(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !deploymentParticipant(i) {
		return denied
	}
	id := r.PathValue("id")
	device, err := s.pendingDeviceAuthorization(r.Context(), i, id)
	if err != nil {
		return err
	}
	out := map[string]any{"authorization_id": id, "device_alias": device.Alias, "os": device.OS, "arch": device.Arch, "expires_at": at(device.Expires)}
	if device.Kind == "cli" {
		scopes, err := authorizationScopes(device.ScopesJSON)
		if err != nil {
			return err
		}
		out["kind"], out["client_name"] = device.Kind, device.Alias
		out["scopes"], out["scopes_allowed"] = scopes, checkScopeCeiling(i.Role, scopes) == nil
	}
	respond(w, 200, out)
	return nil
}
func (s *Server) confirmDevice(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !deploymentParticipant(i) {
		return denied
	}
	var q struct {
		ID       string `json:"authorization_id"`
		Code     string `json:"user_code"`
		Decision string `json:"decision"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	if q.Decision != "approve" && q.Decision != "deny" {
		return invalid
	}
	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var hash, kind, scopesJSON string
	var attempts int
	var deployment sql.NullString
	err = tx.QueryRow(s.dialect.ForUpdate("SELECT user_code,attempts,deployment_attempt,kind,scopes_json FROM authorizations WHERE id=$1 AND expires>$2 AND state='pending'"),
		q.ID, time.Now().Unix()).Scan(&hash, &attempts, &deployment, &kind, &scopesJSON)
	if err != nil {
		return err
	}
	if err = s.lockPortal(r, tx, i); err != nil {
		return err
	}
	if deployment.Valid {
		var owner bool
		if err = tx.QueryRow(`SELECT EXISTS(SELECT 1 FROM deployment_attempts WHERE id=$1 AND tenant=$2 AND member=$3 AND bound=0)`,
			deployment.String, i.Tenant, i.Member).Scan(&owner); err != nil {
			return err
		}
		if !owner {
			return notFound
		}
	}
	if kind == "cli" {
		cookie, err := r.Cookie("yue_session")
		if err != nil || subtle.ConstantTimeCompare([]byte(r.Header.Get("X-CSRF-Token")), []byte(sessionCSRF(cookie.Value))) != 1 {
			return denied
		}
	}
	valid := subtle.ConstantTimeCompare([]byte(hash), []byte(protocol.SHA([]byte(strings.ToUpper(strings.TrimSpace(q.Code)))))) == 1
	if valid && q.Decision == "approve" && kind == "cli" {
		var allowed int
		if err = tx.QueryRowContext(r.Context(), "SELECT allow_member_api_keys FROM tenants WHERE id=$1", i.Tenant).Scan(&allowed); err != nil {
			return err
		}
		if allowed != 1 {
			return memberKeysDisabled
		}
		scopes, err := authorizationScopes(scopesJSON)
		if err != nil {
			return err
		}
		if scopeErr := checkScopeCeiling(i.Role, scopes); scopeErr != nil {
			if _, err = tx.ExecContext(r.Context(), "UPDATE authorizations SET attempts=attempts+1, state='denied_scope', member=NULL WHERE id=$1", q.ID); err != nil {
				return err
			}
			if err = tx.Commit(); err != nil {
				return err
			}
			return scopeErr
		}
	} else if valid && q.Decision == "approve" {
		quota, err := deviceQuota(r.Context(), tx, i.Tenant, i.Member, time.Now(), deployment)
		if err != nil {
			return err
		}
		if !quota.CanBind {
			return quota.bindingError()
		}
	}
	state := "pending"
	if valid {
		state = "confirmed"
		if q.Decision == "deny" {
			state = "denied"
			if deployment.Valid {
				if _, err = tx.Exec("UPDATE deployment_attempts SET canceled=1 WHERE id=$1", deployment.String); err != nil {
					return err
				}
			}
		}
	} else if attempts >= 4 {
		state = "denied"
	}
	if _, err = tx.Exec("UPDATE authorizations SET attempts=attempts+1,state=$1,member=CASE WHEN $2='confirmed' THEN $3 ELSE NULL END WHERE id=$4", state, state, i.Member, q.ID); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if !valid {
		return fault{400, "USER_CODE_INVALID", "验证码有误，连续五次失败后需要重新发起绑定"}
	}
	respond(w, 200, map[string]string{"status": state})
	return nil
}
func (s *Server) pollDevice(w http.ResponseWriter, r *http.Request) error {
	var q struct {
		Code     string `json:"device_code"`
		Verifier string `json:"code_verifier"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	if !challengePattern.MatchString(q.Code) || !verifierPattern.MatchString(q.Verifier) {
		return invalid
	}
	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	now := time.Now()
	var id, challenge, state, alias, osName, build, arch, agent string
	var member, deployment sql.NullString
	var last int64
	err = tx.QueryRow(s.dialect.ForUpdate("SELECT id,challenge,state,alias,os,build,arch,version,member,poll,deployment_attempt FROM authorizations WHERE device_code=$1 AND kind='device' AND expires>$2"),
		protocol.SHA([]byte(q.Code)), now.Unix()).Scan(&id, &challenge, &state, &alias, &osName, &build, &arch, &agent, &member, &last, &deployment)
	if err != nil {
		return err
	}
	if subtle.ConstantTimeCompare([]byte(challenge), []byte(protocol.Challenge(q.Verifier))) != 1 {
		return unauth
	}
	if state == "denied" || state == "consumed" {
		return denied
	}
	if now.Unix()-last < interval {
		w.Header().Set("Retry-After", "5")
		return fault{429, "SLOW_DOWN", "请按规定间隔轮询"}
	}
	if _, err = tx.Exec("UPDATE authorizations SET poll=$1 WHERE id=$2", now.Unix(), id); err != nil {
		return err
	}
	if state == "pending" {
		if err = tx.Commit(); err != nil {
			return err
		}
		respond(w, 200, protocol.DeviceToken{Status: "pending", RetryAfter: interval})
		return nil
	}
	var tenant string
	if err = tx.QueryRow("SELECT m.tenant FROM members m JOIN tenants t ON t.id=m.tenant WHERE m.id=$1 AND m.active=1 AND t.active=1", member).Scan(&tenant); err != nil {
		return err
	}
	if err = s.dialect.Lock(r.Context(), tx, "tenant", tenant); err != nil {
		return err
	}
	var authorized int
	if err = tx.QueryRow("SELECT 1 FROM members m JOIN tenants t ON t.id=m.tenant WHERE m.id=$1 AND m.tenant=$2 AND m.active=1 AND t.active=1", member, tenant).Scan(&authorized); err != nil {
		return err
	}
	now = time.Now()
	quota, err := deviceQuota(r.Context(), tx, tenant, member.String, now, deployment)
	if err != nil {
		return err
	}
	if !quota.CanBind {
		if err = tx.Commit(); err != nil {
			return err
		}
		return quota.bindingError()
	}
	token, device, exp := protocol.Token(), uuid.NewString(), now.Add(90*24*time.Hour)
	if _, err = tx.Exec("INSERT INTO devices(id,tenant,member,alias,os,build,arch,agent,token,expires) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)", device, tenant, member, alias, osName, build, arch, agent, protocol.SHA([]byte(token)), exp.Unix()); err != nil {
		return err
	}
	if err = linkDeploymentDevice(r.Context(), tx, deployment, tenant, member.String, device); err != nil {
		return err
	}
	if _, err = tx.Exec("UPDATE authorizations SET state='consumed' WHERE id=$1", id); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	respond(w, 200, protocol.DeviceToken{Status: "authorized", Device: device, Token: token, Type: "Bearer", Scope: "device.manage", Expiry: at(exp.Unix())})
	return nil
}
func at(t int64) string { return time.Unix(t, 0).UTC().Format(time.RFC3339) }
func (s *Server) revokeDevice(w http.ResponseWriter, r *http.Request, i Identity) error {
	id := r.PathValue("id")
	if !validUUID(id) {
		return notFound
	}
	var q struct {
		Reason string `json:"reason"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	q.Reason = strings.TrimSpace(q.Reason)
	if !bounded(q.Reason, 500) {
		return invalid
	}
	legacy := r.Header.Get("Accept") == protocol.LegacyDeviceMediaType
	var version int64
	if !legacy || r.Header.Get("If-Match") != "" {
		var err error
		version, err = matchVersion(r)
		if err != nil {
			return err
		}
	}
	w.Header().Add("Vary", "Accept")
	return s.mutate(w, r, i, []any{q, version, legacy}, func(tx *sql.Tx) (any, error) {
		ctx := r.Context()
		d, err := readDeviceRecord(tx.QueryRowContext(ctx, `SELECT `+deviceRecordColumns+`
			FROM devices d WHERE d.id=$1 AND d.tenant=$2 AND (d.member=$3 OR $4)`,
			id, i.Tenant, i.Member, i.Admin()))
		if err != nil {
			return nil, err
		}
		now := time.Now().Unix()
		if version != 0 && version != int64(d.version(now)) {
			return nil, fault{409, "VERSION_CONFLICT", "设备状态已变化，请刷新后重试"}
		}
		if !d.revoked {
			if err = revokeDeviceAccess(ctx, tx, w, i, id, q.Reason); err != nil {
				return nil, err
			}
			d.revoked = true
		}
		if legacy {
			return map[string]bool{"revoked": true}, nil
		}
		return d.contract(now)
	})
}

func revokeDeviceAccess(ctx context.Context, tx *sql.Tx, w http.ResponseWriter, i Identity, device, reason string) error {
	change, err := tx.ExecContext(ctx, "UPDATE devices SET revoked=1 WHERE id=$1 AND tenant=$2 AND revoked=0", device, i.Tenant)
	if err != nil {
		return err
	}
	if count, err := change.RowsAffected(); err != nil || count == 0 {
		return err
	}
	if _, err = tx.ExecContext(ctx, "DELETE FROM model_credentials WHERE device=$1", device); err != nil {
		return err
	}
	if _, err = tx.ExecContext(ctx, `UPDATE tasks SET resource_version=resource_version+1,cancel=1,
		status=CASE WHEN status='queued' THEN 'canceled' ELSE status END
		WHERE device=$1 AND status IN ('queued','leased','running','waiting_user')`, device); err != nil {
		return err
	}
	return auditMutation(tx, w, i, "device.revoke", "device", device, reason, auditBool("revoked", false, true))
}

// A device credential can only withdraw its own enrollment. Even after normal
// access ends it can acknowledge this operation, so a lost reply is retryable.
func (s *Server) unlinkDevice(w http.ResponseWriter, r *http.Request) error {
	token, id := bearer(r), r.PathValue("id")
	if token == "" || !validUUID(id) {
		return unauth
	}
	ctx := r.Context()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	i := Identity{Device: id}
	err = tx.QueryRowContext(ctx, "SELECT tenant,member FROM devices WHERE id=$1 AND token=$2", id, protocol.SHA([]byte(token))).Scan(&i.Tenant, &i.Member)
	if errors.Is(err, sql.ErrNoRows) {
		return unauth
	}
	if err != nil {
		return err
	}
	if err = s.dialect.Lock(ctx, tx, "tenant", i.Tenant); err != nil {
		return err
	}
	if err = revokeDeviceAccess(ctx, tx, w, i, id, "员工在部署器确认解除绑定"); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func (s *Server) issueModel(w http.ResponseWriter, r *http.Request, i Identity) error {
	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s.lockDevice(r, tx, i); err != nil {
		return err
	}
	now := time.Now()
	until := now.Add(30 * 24 * time.Hour)
	raw := protocol.Token()
	if _, err = tx.Exec("DELETE FROM model_credentials WHERE device=$1 AND expires<=$2", i.Device, now.Unix()); err != nil {
		return err
	}
	if _, err = tx.Exec("UPDATE model_credentials SET expires=$1 WHERE device=$2 AND expires>$1", now.Add(24*time.Hour).Unix(), i.Device); err != nil {
		return err
	}
	if _, err = tx.Exec("INSERT INTO model_credentials VALUES($1,$2,$3)", protocol.SHA([]byte(raw)), i.Device, until.Unix()); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	respond(w, 200, map[string]string{"access_token": raw, "expires_at": at(until.Unix()), "scope": "inference", "token_type": "Bearer"})
	return nil
}
