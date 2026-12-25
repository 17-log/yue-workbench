package management

import (
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

func validCLIPlatform(osName, arch string) bool {
	return (osName == "linux" || osName == "macos" || osName == "windows") && (arch == "x64" || arch == "arm64")
}

func clientVersionHeader(r *http.Request) string {
	v := strings.TrimSpace(r.Header.Get("X-YUE-Client-Version"))
	if len(v) > 100 || !utf8.ValidString(v) || strings.IndexFunc(v, unicode.IsControl) >= 0 {
		return ""
	}
	return v
}

func (s *Server) clientDeviceLogin(w http.ResponseWriter, r *http.Request) error {
	var q struct {
		ClientName string   `json:"client_name"`
		OS         string   `json:"os"`
		Arch       string   `json:"arch"`
		Scopes     []string `json:"scopes"`
		Challenge  string   `json:"code_challenge"`
		Method     string   `json:"code_challenge_method"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	if q.Scopes != nil && len(q.Scopes) == 0 {
		return detailedFault{fault{400, "INVALID_SCOPE", "请求包含未知权限"}, map[string]any{"unknown": []string{}}}
	}
	if strings.TrimSpace(q.ClientName) == "" || utf8.RuneCountInString(q.ClientName) > 80 || strings.IndexFunc(q.ClientName, unicode.IsControl) >= 0 ||
		!validCLIPlatform(q.OS, q.Arch) || q.Method != "S256" || !challengePattern.MatchString(q.Challenge) {
		return invalid
	}
	scopes, err := normalizeClientScopes(q.Scopes)
	if err != nil {
		return err
	}

	id, code, userCode := uuid.NewString(), protocol.Token(), strings.ToUpper(hex.EncodeToString(protocol.Random(4)))
	_, err = s.DB.ExecContext(r.Context(), `INSERT INTO authorizations(id,device_code,user_code,challenge,alias,os,build,arch,version,expires,kind,scopes_json)
 VALUES($1,$2,$3,$4,$5,$6,'',$7,$8,$9,'cli',$10)`, id, protocol.SHA([]byte(code)), protocol.SHA([]byte(userCode)), q.Challenge,
		strings.TrimSpace(q.ClientName), q.OS, q.Arch, clientVersionHeader(r), time.Now().Add(10*time.Minute).Unix(), storedClientScopes(scopes))
	if err != nil {
		return err
	}
	respond(w, 201, map[string]any{"authorization_id": id, "device_code": code, "user_code": userCode,
		"verification_url": strings.TrimRight(s.Config.PublicURL, "/") + "/?authorize=" + id, "interval": interval, "expires_in": 600})
	return nil
}

// Only the empty database string denotes full access, never malformed JSON.
func authorizationScopes(raw string) ([]string, error) {
	if raw == "" {
		return []string{}, nil
	}
	var requested []string
	if json.Unmarshal([]byte(raw), &requested) != nil || len(requested) == 0 {
		return nil, invalid
	}
	return normalizeClientScopes(requested)
}

func (s *Server) clientDeviceToken(w http.ResponseWriter, r *http.Request) error {
	var q struct {
		Code     string `json:"device_code"`
		Verifier string `json:"code_verifier"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	ctx := r.Context()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	var id, challenge, state, alias, raw string
	var member sql.NullString
	var last, expires int64
	err = tx.QueryRowContext(ctx, s.dialect.ForUpdate(`SELECT id,challenge,state,alias,member,poll,expires,scopes_json
 FROM authorizations WHERE device_code=$1 AND kind='cli'`), protocol.SHA([]byte(q.Code))).Scan(&id, &challenge, &state, &alias, &member, &last, &expires, &raw)
	if err != nil {
		return err
	}
	if !verifierPattern.MatchString(q.Verifier) || subtle.ConstantTimeCompare([]byte(challenge), []byte(protocol.Challenge(q.Verifier))) != 1 {
		return unauth
	}
	switch state {
	case "denied", "consumed":
		return fault{403, "ACCESS_DENIED", "登录申请已拒绝或已使用"}
	case "denied_scope":
		return fault{403, "SCOPE_EXCEEDS_ROLE", "请求权限超出当前角色"}
	}
	now := time.Now().Unix()
	if expires <= now {
		return fault{410, "DEVICE_LOGIN_EXPIRED", "登录申请已过期，请重新发起登录"}
	}
	if now-last < interval {
		w.Header().Set("Retry-After", "5")
		return fault{429, "SLOW_DOWN", "请按规定间隔轮询"}
	}
	if _, err = tx.ExecContext(ctx, "UPDATE authorizations SET poll=$1 WHERE id=$2", now, id); err != nil {
		return err
	}
	if state == "pending" {
		if err = tx.Commit(); err != nil {
			return err
		}
		respond(w, 200, map[string]any{"status": "pending", "retry_after": interval})
		return nil
	}
	if state != "confirmed" || !member.Valid {
		return denied
	}
	scopes, err := authorizationScopes(raw)
	if err != nil {
		return err
	}
	out, err := s.mintClientKey(ctx, tx, w, member.String, alias, scopes, "member_api_key.device_login")
	if err != nil {
		var f fault
		if errors.As(err, &f) && f.code == "SCOPE_EXCEEDS_ROLE" {
			if _, updateErr := tx.ExecContext(ctx, "UPDATE authorizations SET state='denied_scope',member=NULL WHERE id=$1", id); updateErr != nil {
				return updateErr
			}
			if commitErr := tx.Commit(); commitErr != nil {
				return commitErr
			}
		}
		return err
	}
	if _, err = tx.ExecContext(ctx, "UPDATE authorizations SET state='consumed' WHERE id=$1", id); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	out["status"] = "approved"
	respond(w, 200, out)
	return nil
}

func (s *Server) clientLogout(w http.ResponseWriter, r *http.Request, ac clientAuthContext) error {
	ctx := r.Context()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s.dialect.Lock(ctx, tx, "tenant", ac.Tenant); err != nil {
		return err
	}
	result, err := tx.ExecContext(ctx, "UPDATE member_api_keys SET revoked=1 WHERE tenant=$1 AND member=$2 AND id=$3 AND revoked=0", ac.Tenant, ac.Member, ac.KeyID)
	if err != nil {
		return err
	}
	if n, err := result.RowsAffected(); err != nil {
		return err
	} else if n != 1 {
		return unauth
	}
	ac.Device = ""
	if err = auditMutation(tx, w, ac.Identity, "member_api_key.client_logout", "member_api_key", ac.KeyID, ac.KeyName, auditBool("revoked", false, true)); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	respond(w, 200, map[string]bool{"ok": true, "revoked": true})
	return nil
}
