package management

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/17-log/yue-workbench/internal/web"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

const deploymentSchema = `
CREATE TABLE deployment_attempts (
	id TEXT PRIMARY KEY, tenant TEXT NOT NULL REFERENCES tenants(id), member TEXT NOT NULL REFERENCES members(id),
	slot TEXT NOT NULL, target TEXT NOT NULL, created BIGINT NOT NULL, started BIGINT NOT NULL DEFAULT 0,
	device TEXT REFERENCES devices(id), invited BIGINT NOT NULL DEFAULT 0, downloaded BIGINT NOT NULL DEFAULT 0,
	prechecked BIGINT NOT NULL DEFAULT 0, bound BIGINT NOT NULL DEFAULT 0, installed BIGINT NOT NULL DEFAULT 0,
	runtime_verified BIGINT NOT NULL DEFAULT 0, business_verified BIGINT NOT NULL DEFAULT 0,
	precheck_result TEXT NOT NULL DEFAULT '', precheck_code TEXT NOT NULL DEFAULT '', os TEXT NOT NULL DEFAULT '',
	arch TEXT NOT NULL DEFAULT '', build TEXT NOT NULL DEFAULT '', agent TEXT NOT NULL DEFAULT '', eligible INTEGER NOT NULL DEFAULT 0,
	blocked INTEGER NOT NULL DEFAULT 0, unsupported INTEGER NOT NULL DEFAULT 0, failed INTEGER NOT NULL DEFAULT 0,
	failure_code TEXT NOT NULL DEFAULT '', canceled INTEGER NOT NULL DEFAULT 0,
	manual_install INTEGER NOT NULL DEFAULT 0, admin_intervention INTEGER NOT NULL DEFAULT 0,
	UNIQUE(tenant,member,slot,target), UNIQUE(device)
);
CREATE INDEX deployment_attempts_cohort ON deployment_attempts(tenant,started,id);
ALTER TABLE authorizations ADD COLUMN deployment_attempt TEXT REFERENCES deployment_attempts(id);
ALTER TABLE usage_requests ADD COLUMN deployment_use_at BIGINT NOT NULL DEFAULT 0;
CREATE INDEX deployment_business_uses ON usage_requests(tenant,device,deployment_use_at) WHERE deployment_use_at>0;
`

const pilotObservationSchema = `
ALTER TABLE deployment_attempts ADD COLUMN precheck_account TEXT NOT NULL DEFAULT '';
ALTER TABLE deployment_attempts ADD COLUMN precheck_portal_route TEXT NOT NULL DEFAULT '';
`

const deploymentStatusSchema = `
ALTER TABLE deployment_attempts ADD COLUMN last_precheck_at BIGINT NOT NULL DEFAULT 0;
ALTER TABLE deployment_attempts ADD COLUMN last_precheck_code TEXT NOT NULL DEFAULT '';
`

const deploymentInstallerSchema = `
ALTER TABLE deployment_attempts ADD COLUMN installer_sha256 TEXT NOT NULL DEFAULT '';
ALTER TABLE deployment_attempts ADD COLUMN installer_version TEXT NOT NULL DEFAULT '';
ALTER TABLE devices ADD COLUMN enrollment_installer_sha256 TEXT NOT NULL DEFAULT '';
ALTER TABLE devices ADD COLUMN enrollment_installer_version TEXT NOT NULL DEFAULT '';
`

var deploymentInstallerChanged = fault{409, "DEPLOYMENT_INSTALLER_CHANGED", "门户安装包已更新。请从使用指引为新版安装包发起部署。"}
var deploymentResumeNeedsFullDownload = fault{409, "DEPLOYMENT_FULL_DOWNLOAD_REQUIRED", "旧下载缺少安装包摘要。请从使用指引重新完整下载。"}

var deploymentInstallers = map[string]string{
	"windows-x64": "YUE-Workbench-Windows-x64-Setup.exe",
	"macos-arm64": "YUE-Workbench-macOS-Apple-Silicon.zip",
	"macos-x64":   "YUE-Workbench-macOS-Intel.zip",
	"linux-x64":   "YUE-Workbench-Linux-x64.tar.gz",
	"linux-arm64": "YUE-Workbench-Linux-arm64.tar.gz",
}

func (s *Server) linuxDownloadCandidate(target string) (string, []byte, bool) {
	if s.Config.Downloads == "" || s.signedInstallerRequiresApproval() {
		return "", nil, false
	}
	var candidates []string
	switch target {
	case "linux-x64":
		candidates = []string{"YUE-Workbench-Linux-x64.tar.gz", "YUE-Workbench-Linux-x64", "YUE-Workbench-linux-x64"}
	case "linux-arm64":
		candidates = []string{"YUE-Workbench-Linux-arm64.tar.gz", "YUE-Workbench-Linux-arm64", "YUE-Workbench-linux-arm64"}
	default:
		return "", nil, false
	}
	for _, cand := range candidates {
		p := filepath.Join(s.Config.Downloads, cand)
		info, err := os.Stat(p)
		if err == nil && info.Mode().IsRegular() && info.Size() > 0 && info.Size() <= 64<<20 {
			if raw, rErr := os.ReadFile(p); rErr == nil && len(raw) > 0 {
				return cand, raw, true
			}
		}
	}
	return "", nil, false
}

func (s *Server) deploymentOptionsWithLinux(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !s.Config.SelfHosted {
		return s.deploymentOptions(w, r, i)
	}
	if !deploymentParticipant(i) {
		return denied
	}
	ctx := r.Context()
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	builds, err := s.deploymentBuilds(ctx, tx, i.Tenant, "")
	if err != nil {
		return err
	}
	items := make([]deploymentOption, 0, 5)
	for _, target := range []string{"windows-x64", "macos-arm64", "macos-x64", "linux-x64", "linux-arm64"} {
		osName, arch, _ := strings.Cut(target, "-")
		pin, _ := protocol.RuntimeFor(osName, arch)
		installer := s.deploymentInstaller(target, len(builds[target]) != 0)
		if strings.HasPrefix(target, "linux-") && installer == "external" {
			if _, _, ok := s.linuxDownloadCandidate(target); ok || s.Config.SelfHosted {
				installer = "preview"
			}
		}
		o := deploymentOption{Target: target, Builds: builds[target], Installer: installer, RuntimeBytes: pin.Size}
		if o.Builds == nil {
			o.Builds = []string{}
		}
		items = append(items, o)
	}
	respond(w, http.StatusOK, map[string]any{"items": items})
	return nil
}

type deploymentAttempt struct {
	ID, Tenant, Target string
	Bound              int64
}

type deploymentAttemptStatus struct {
	ID              string `json:"attempt_id"`
	Target          string `json:"target"`
	Member          string `json:"member_name"`
	Device          string `json:"device_id,omitempty"`
	DeviceAlias     string `json:"device_alias,omitempty"`
	Revoked         bool   `json:"device_revoked,omitempty"`
	Build           string `json:"os_build,omitempty"`
	Agent           string `json:"agent_version,omitempty"`
	Account         string `json:"account,omitempty"`
	Route           string `json:"portal_route,omitempty"`
	Result          string `json:"precheck_result,omitempty"`
	CheckedAt       string `json:"last_precheck_at,omitempty"`
	Code            string `json:"last_precheck_code,omitempty"`
	Advice          string `json:"precheck_guidance,omitempty"`
	FirstCode       string `json:"first_precheck_code,omitempty"`
	Failure         string `json:"first_failure_code,omitempty"`
	InstallerSHA256 string `json:"downloaded_installer_sha256,omitempty"`
	DesiredRelease  string `json:"desired_release_version,omitempty"`
	ObservedRelease string `json:"observed_release_version,omitempty"`
	ReleaseStage    string `json:"release_stage,omitempty"`
	ReleaseIssue    string `json:"release_issue,omitempty"`
	Started         bool   `json:"started"`
	Verified        bool   `json:"business_verified"`
}

func (s *Server) getDeploymentAttempt(w http.ResponseWriter, r *http.Request, i Identity) error {
	id := r.PathValue("id")
	if !deploymentParticipant(i) || !validUUID(id) {
		return notFound
	}
	ctx := r.Context()
	tx, err := s.usageReadTx(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var result deploymentAttemptStatus
	var member, desired, observed string
	var checked, verified int64
	err = tx.QueryRowContext(ctx, `SELECT a.id,a.target,m.name,COALESCE(d.id,''),COALESCE(d.alias,''),COALESCE(d.revoked,0)>0,
		a.build,a.agent,a.precheck_account,a.precheck_portal_route,a.precheck_result,a.last_precheck_at,a.last_precheck_code,
		a.precheck_code,a.failure_code,a.installer_sha256,COALESCE(desired.version,''),COALESCE(observed.version,''),a.started>0,a.business_verified>0,
		a.member,COALESCE(d.desired_release,''),COALESCE(d.observed_release,''),COALESCE(d.release_verified_at,0)
		FROM deployment_attempts a JOIN members m ON m.tenant=a.tenant AND m.id=a.member
		LEFT JOIN devices d ON d.tenant=a.tenant AND d.id=a.device
		LEFT JOIN releases desired ON desired.tenant=a.tenant AND desired.id=d.desired_release
		LEFT JOIN releases observed ON observed.tenant=a.tenant AND observed.id=d.observed_release
		WHERE a.id=$1 AND a.tenant=$2 AND (a.member=$3 OR $4)`, id, i.Tenant, i.Member, i.Admin()).
		Scan(&result.ID, &result.Target, &result.Member, &result.Device, &result.DeviceAlias, &result.Revoked,
			&result.Build, &result.Agent, &result.Account, &result.Route, &result.Result, &checked, &result.Code,
			&result.FirstCode, &result.Failure, &result.InstallerSHA256, &result.DesiredRelease, &result.ObservedRelease, &result.Started, &result.Verified, &member, &desired, &observed, &verified)
	if err != nil {
		return err
	}
	if checked > 0 {
		result.CheckedAt = at(checked)
	}
	result.Advice = protocol.DeploymentIssue(result.Code)
	if result.Device != "" && !result.Revoked {
		if err = s.deploymentReleaseProgress(ctx, tx, i.Tenant, member, desired, observed, verified, &result); err != nil {
			return err
		}
	}
	respond(w, 200, result)
	return nil
}

func (s *Server) deploymentReleaseProgress(ctx context.Context, tx *sql.Tx, tenant, member, desired, observed string, verified int64, result *deploymentAttemptStatus) error {
	if desired == "" {
		grant, err := s.readModelGrant(ctx, tx, tenant, member)
		if err != nil {
			return err
		}
		result.ReleaseStage = "waiting_assignment"
		if len(grant.Effective) == 0 {
			result.ReleaseStage = "waiting_model_access"
		} else if s.Config.Demo && result.Verified {
			result.ReleaseStage = "verified"
		}
		return nil
	}
	release, err := s.releaseReady(ctx, tx, tenant, desired)
	if errors.Is(err, releaseUnavailable) || errors.Is(err, sql.ErrNoRows) {
		result.ReleaseStage = "release_unavailable"
		return nil
	}
	if err != nil {
		return err
	}
	if err = s.modelGranted(ctx, tx, Identity{Tenant: tenant, Member: member}, release.manifest.Model); err != nil {
		if errors.Is(err, errModelDenied) {
			result.ReleaseStage = "waiting_model_access"
			return nil
		}
		return err
	}
	if desired == observed && verified > 0 {
		result.ReleaseStage = "verified"
		return nil
	}
	var state, code, rollout string
	var expires int64
	err = tx.QueryRowContext(ctx, `SELECT t.status,t.err,t.expires,COALESCE(r.state,'') FROM tasks t
		LEFT JOIN rollouts r ON t.rollout_id=r.id AND r.tenant=t.tenant
		WHERE t.tenant=$1 AND t.device=$2 AND t.release_id=$3 AND t.action='apply_release'
		ORDER BY t.created DESC,t.id DESC LIMIT 1`, tenant, result.Device, desired).Scan(&state, &code, &expires, &rollout)
	if errors.Is(err, sql.ErrNoRows) {
		result.ReleaseStage = "waiting_assignment"
		return nil
	}
	if err != nil {
		return err
	}
	switch {
	case state == "succeeded":
		result.ReleaseStage = "verification_pending"
	case state == "failed" || state == "canceled" || expires <= time.Now().Unix():
		result.ReleaseStage, result.ReleaseIssue = "needs_retry", code
	case rollout == "paused":
		result.ReleaseStage = "waiting_release_resume"
	default:
		result.ReleaseStage = "waiting_device"
	}
	return nil
}

func (s *Server) deploymentCode(id string, day int64) string {
	hash := hmac.New(sha256.New, s.urlKey)
	_, _ = hash.Write([]byte("deployment-v1\x00" + id + "\x00" + strconv.FormatInt(day, 10)))
	return id + "." + base64.RawURLEncoding.EncodeToString(hash.Sum(nil))
}

func (s *Server) deploymentByCode(ctx context.Context, db queryer, code string) (deploymentAttempt, error) {
	var result deploymentAttempt
	id, _, ok := strings.Cut(code, ".")
	day := time.Now().Unix() / 86400
	if !ok || !validUUID(id) || (!hmac.Equal([]byte(s.deploymentCode(id, day)), []byte(code)) &&
		!hmac.Equal([]byte(s.deploymentCode(id, day-1)), []byte(code))) {
		return result, notFound
	}
	err := db.QueryRowContext(ctx, `SELECT a.id,a.tenant,a.target,a.bound
		FROM deployment_attempts a JOIN members m ON m.id=a.member AND m.tenant=a.tenant JOIN tenants t ON t.id=a.tenant
		WHERE a.id=$1 AND m.active=1 AND t.active=1 AND t.status='active'`, id).Scan(&result.ID, &result.Tenant, &result.Target, &result.Bound)
	if errors.Is(err, sql.ErrNoRows) {
		return result, notFound
	}
	return result, err
}

func deploymentParticipant(i Identity) bool {
	switch i.Role {
	case "admin", "dept_admin", "member", "reviewer", "ops":
		return true
	}
	return false
}

func (s *Server) startDeployment(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !deploymentParticipant(i) {
		return denied
	}
	var q struct {
		Slot   string `json:"slot"`
		Target string `json:"target"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	if !validUUID(q.Slot) || deploymentInstallers[q.Target] == "" {
		return invalid
	}
	ctx := r.Context()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s.lockPortal(r, tx, i); err != nil {
		return err
	}
	now := time.Now().Unix()
	if _, err = tx.ExecContext(ctx, `INSERT INTO deployment_attempts(id,tenant,member,slot,target,created,invited)
		VALUES($1,$2,$3,$4,$5,$6,COALESCE((SELECT MIN(created) FROM audit WHERE tenant=$2 AND target=$3
		AND action IN ('member.invite','member.email_invite')),0)) ON CONFLICT(tenant,member,slot,target) DO NOTHING`,
		uuid.NewString(), i.Tenant, i.Member, q.Slot, q.Target, now); err != nil {
		return err
	}
	var id, pinned string
	var bound int64
	if err = tx.QueryRowContext(ctx, `SELECT id,bound,installer_sha256 FROM deployment_attempts WHERE tenant=$1 AND member=$2 AND slot=$3 AND target=$4`,
		i.Tenant, i.Member, q.Slot, q.Target).Scan(&id, &bound, &pinned); err != nil {
		return err
	}
	installer, err := s.deploymentAttemptInstaller(ctx, tx, i.Tenant, q.Target)
	if err != nil {
		return err
	}
	if strings.HasPrefix(q.Target, "linux-") && installer == "external" && s.Config.SelfHosted {
		installer = "preview"
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	result := map[string]any{"attempt_id": id, "bound": bound > 0, "installer": installer}
	if bound == 0 {
		result["code"] = s.deploymentCode(id, now/86400)
	}
	if installer == "signed" || installer == "preview" {
		result["download_url"] = "/deployment-download/" + id
	}
	if installer == "signed" {
		current := s.downloads.InstallerSHA256(deploymentInstallers[q.Target])
		if pinned != "" && pinned != current {
			result["installer"] = "changed"
			delete(result, "download_url")
		} else {
			result["installer_sha256"] = current
		}
	}
	respond(w, 200, result)
	return nil
}

func (s *Server) deploymentDownload(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !deploymentParticipant(i) || !validUUID(r.PathValue("id")) {
		return notFound
	}
	ctx := r.Context()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s.lockPortal(r, tx, i); err != nil {
		return err
	}
	id := r.PathValue("id")
	var target, pinned string
	var downloaded int64
	if err = tx.QueryRowContext(ctx, `SELECT target,downloaded,installer_sha256 FROM deployment_attempts WHERE id=$1 AND tenant=$2 AND member=$3`,
		id, i.Tenant, i.Member).Scan(&target, &downloaded, &pinned); err != nil {
		return err
	}
	installer, err := s.deploymentAttemptInstaller(ctx, tx, i.Tenant, target)
	if err != nil {
		return err
	}
	if strings.HasPrefix(target, "linux-") && installer == "external" {
		if _, _, ok := s.linuxDownloadCandidate(target); ok {
			installer = "preview"
		}
	}
	if installer == installerApprovalPending {
		return fault{404, "DEPLOYMENT_INSTALLER_NOT_APPROVED", "当前安装包未获本企业发布批准，请回使用指引刷新或联系企业 IT"}
	}
	if installer == "external" {
		return notFound
	}
	var digest, version string
	if s.signedInstallerRequiresApproval() {
		digest = s.downloads.InstallerSHA256(deploymentInstallers[target])
		version = protocol.Version
		if pinned != "" && pinned != digest {
			return deploymentInstallerChanged
		}
		if pinned == "" && downloaded != 0 && r.Method == http.MethodGet && r.Header.Get("Range") != "" {
			return deploymentResumeNeedsFullDownload
		}
	}
	if r.Method == http.MethodGet {
		if _, err = tx.ExecContext(ctx, `UPDATE deployment_attempts SET downloaded=CASE WHEN downloaded=0 THEN $1 ELSE downloaded END,
			started=CASE WHEN started=0 THEN $1 ELSE started END,installer_sha256=$3,installer_version=$4
			WHERE id=$2 AND (downloaded=0 OR (installer_sha256='' AND $3<>''))`, time.Now().Unix(), id, digest, version); err != nil {
			return err
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	s.serveDeploymentInstaller(w, r, target, digest)
	return nil
}

func (s *Server) serveDeploymentInstaller(w http.ResponseWriter, r *http.Request, target, digest string) {
	if strings.HasPrefix(target, "linux-") {
		if name, raw, ok := s.linuxDownloadCandidate(target); ok {
			w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
			w.Header().Set("Content-Type", "application/octet-stream")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(raw)
			return
		}
	}
	req := r.Clone(r.Context())
	req.URL.Path = "/downloads/" + deploymentInstallers[target]
	req.URL.RawPath = ""
	if digest != "" {
		w.Header().Set("ETag", `"`+digest+`"`)
	}
	web.Handler(s.downloads).ServeHTTP(w, req)
}

func (s *Server) recordDeploymentPrecheck(w http.ResponseWriter, r *http.Request) error {
	scheme, code, valid := strings.Cut(r.Header.Get("Authorization"), " ")
	if !valid || !strings.EqualFold(scheme, "Bearer") || len(code) != 80 {
		return notFound
	}
	var q protocol.DeploymentPrecheck
	if err := decode(w, r, &q); err != nil {
		return err
	}
	switch q.Result {
	case "candidate", "blocked", "unsupported", "unknown":
	default:
		return invalid
	}
	switch q.Account {
	case "", "user", "system", "service", "unknown":
	default:
		return invalid
	}
	switch q.Network {
	case "", "direct", "proxy", "unknown":
	default:
		return invalid
	}
	if len(q.OS) > 32 || len(q.Arch) > 16 || len(q.Build) > 100 || !bounded(q.Agent, 100) ||
		(q.Result == "candidate" && q.Code != "") || (q.Result != "candidate" && !diagnosticCode.MatchString(q.Code)) {
		return invalid
	}
	ctx := r.Context()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	a, err := s.deploymentByCode(ctx, tx, code)
	if err != nil {
		return err
	}
	if err = s.dialect.Lock(ctx, tx, "tenant", a.Tenant); err != nil {
		return err
	}
	a, err = s.deploymentByCode(ctx, tx, code)
	if err != nil {
		return err
	}
	if a.Bound != 0 {
		return conflict
	}
	if q.OS+"-"+q.Arch != a.Target && q.Result == "candidate" {
		q.Result, q.Code = "unsupported", "INSTALLER_TARGET_MISMATCH"
	}
	eligible := false
	if q.Result == "candidate" || q.Result == "blocked" {
		eligible, err = s.deploymentEnvironment(ctx, tx, a, q)
		if err != nil {
			return err
		}
	}
	now := time.Now().Unix()
	_, err = tx.ExecContext(ctx, `UPDATE deployment_attempts SET started=CASE WHEN started=0 THEN $1 ELSE started END,
		prechecked=CASE WHEN prechecked=0 THEN $1 ELSE prechecked END,
		precheck_result=$2,precheck_code=CASE WHEN precheck_code='' THEN $3 ELSE precheck_code END,os=$4,arch=$5,build=$6,agent=$7,
		eligible=CASE WHEN $8 THEN 1 ELSE eligible END,blocked=CASE WHEN $2='blocked' THEN 1 ELSE blocked END,
		unsupported=CASE WHEN $2='unsupported' THEN 1 ELSE unsupported END,
		precheck_account=$9,precheck_portal_route=$10,last_precheck_at=$1,last_precheck_code=$3 WHERE id=$11`,
		now, q.Result, q.Code, q.OS, q.Arch, q.Build, q.Agent, eligible, q.Account, q.Network, a.ID)
	if err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	respond(w, 200, q)
	return nil
}

func (s *Server) deploymentEnvironment(ctx context.Context, tx *sql.Tx, a deploymentAttempt, q protocol.DeploymentPrecheck) (bool, error) {
	if q.OS+"-"+q.Arch != a.Target || q.Agent != protocol.Version {
		return false, nil
	}
	builds, err := s.deploymentBuilds(ctx, tx, a.Tenant, a.Target)
	if err != nil {
		return false, err
	}
	return slices.Contains(builds[a.Target], q.Build), nil
}

func (s *Server) deploymentForAuthorization(ctx context.Context, code, osName, arch, build, agent string) (sql.NullString, error) {
	if code == "" {
		return sql.NullString{}, nil
	}
	a, err := s.deploymentByCode(ctx, s.DB, code)
	if err != nil {
		return sql.NullString{}, err
	}
	if a.Bound != 0 || (!s.Config.SelfHosted && a.Target != osName+"-"+arch) {
		return sql.NullString{}, conflict
	}
	var checked bool
	err = s.DB.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM deployment_attempts WHERE id=$1 AND precheck_result='candidate'
		AND os=$2 AND arch=$3 AND build=$4 AND agent=$5)`, a.ID, osName, arch, build, agent).Scan(&checked)
	if err != nil {
		return sql.NullString{}, err
	}
	if !checked {
		if !s.Config.SelfHosted {
			return sql.NullString{}, conflict
		}
		// In self-hosted mode, GUI/direct onboarding may bind without running /deployment-precheck first.
		now := time.Now().Unix()
		if _, err := s.DB.ExecContext(ctx, `
			UPDATE deployment_attempts
			SET started=CASE WHEN started=0 THEN $1 ELSE started END,
			    prechecked=CASE WHEN prechecked=0 THEN $1 ELSE prechecked END,
			    precheck_result='candidate',
			    os=$2, arch=$3, build=$4, agent=$5, target=$6,
			    last_precheck_at=CASE WHEN last_precheck_at=0 THEN $1 ELSE last_precheck_at END
			WHERE id=$7 AND bound=0`,
			now, osName, arch, build, agent, osName+"-"+arch, a.ID); err != nil {
			return sql.NullString{}, err
		}
	}
	return sql.NullString{String: a.ID, Valid: true}, nil
}

func linkDeploymentDevice(ctx context.Context, tx *sql.Tx, attempt sql.NullString, tenant, member, device string) error {
	if !attempt.Valid {
		return nil
	}
	var previous sql.NullString
	var bound int64
	var digest, version string
	if err := tx.QueryRowContext(ctx, `SELECT a.device,a.bound,a.installer_sha256,a.installer_version
		FROM deployment_attempts a JOIN devices d ON d.id=$4
		WHERE a.id=$1 AND a.tenant=$2 AND a.member=$3 AND a.precheck_result='candidate'
		AND a.os=d.os AND a.arch=d.arch AND a.build=d.build AND a.agent=d.agent`,
		attempt.String, tenant, member, device).Scan(&previous, &bound, &digest, &version); err != nil {
		return err
	}
	if bound != 0 {
		return conflict
	}
	if previous.Valid {
		// Recover when token issuance succeeded but its response or local storage failed.
		if _, err := tx.ExecContext(ctx, "UPDATE devices SET revoked=1 WHERE id=$1", previous.String); err != nil {
			return err
		}
	}
	if digest != "" {
		if _, err := tx.ExecContext(ctx, "UPDATE devices SET enrollment_installer_sha256=$1,enrollment_installer_version=$2 WHERE id=$3",
			digest, version, device); err != nil {
			return err
		}
	}
	_, err := tx.ExecContext(ctx, `UPDATE deployment_attempts SET device=$1 WHERE id=$2`, device, attempt.String)
	return err
}

func deploymentTaskResult(ctx context.Context, tx *sql.Tx, i Identity, action, release, state, code string, now int64) error {
	switch action {
	case "apply_release", "install_client", "apply_config", "validate_sample":
	default:
		return nil
	}
	switch state {
	case "succeeded":
		if action != "apply_release" && action != "install_client" {
			return nil
		}
		_, err := tx.ExecContext(ctx, `UPDATE deployment_attempts SET installed=CASE WHEN installed=0 THEN $1 ELSE installed END,
			eligible=CASE WHEN $2<>'' AND precheck_result='candidate' THEN 1 ELSE eligible END
			WHERE tenant=$3 AND device=$4 AND bound>0 AND business_verified=0`, now, release, i.Tenant, i.Device)
		return err
	case "failed":
		_, err := tx.ExecContext(ctx, `UPDATE deployment_attempts SET failed=1,failure_code=CASE WHEN failed=0 THEN $1 ELSE failure_code END
			WHERE tenant=$2 AND device=$3 AND business_verified=0`, code, i.Tenant, i.Device)
		return err
	case "canceled":
		if code != "TASK_CANCELED" {
			return nil
		}
		_, err := tx.ExecContext(ctx, `UPDATE deployment_attempts SET canceled=1 WHERE tenant=$1 AND device=$2 AND business_verified=0`, i.Tenant, i.Device)
		return err
	}
	return nil
}

func deploymentHeartbeat(ctx context.Context, tx *sql.Tx, i Identity, now time.Time, client string, q protocol.HeartbeatInput, settledSample bool) error {
	v := q.Validation
	installed := client == protocol.Codex && v.Installation.Status == "passed" && v.Installation.Evidence == "automatic"
	runtime := installed && v.Launch.Status == "passed" && v.Launch.Evidence == "automatic"
	business := runtime && q.Config != nil && *q.Config != "" && settledSample &&
		v.ToolChain.Status == "passed" && v.ToolChain.Evidence == "automatic" &&
		v.Business.Status == "passed" && v.Business.Evidence == "automatic"
	_, err := tx.ExecContext(ctx, `UPDATE deployment_attempts SET bound=CASE WHEN bound=0 THEN $1 ELSE bound END,
		installed=CASE WHEN installed=0 AND manual_install=1 AND $2 THEN $1 ELSE installed END,
		runtime_verified=CASE WHEN runtime_verified=0 AND (installed>0 OR (manual_install=1 AND $2)) AND $3 THEN $1 ELSE runtime_verified END,
		business_verified=CASE WHEN (installed>0 OR (manual_install=1 AND $2)) AND $4 THEN $7 ELSE business_verified END
		WHERE tenant=$5 AND device=$6 AND business_verified=0`, now.Unix(), installed, runtime, business, i.Tenant, i.Device, now.UnixMicro())
	return err
}
