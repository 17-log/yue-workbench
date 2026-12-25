package management

import (
	"database/sql"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

func newUUIDString() string {
	return uuid.NewString()
}

type onboardingStatusView struct {
	KeyOrClientConnected bool   `json:"key_or_client_connected"`
	FirstRequestSettled  bool   `json:"first_request_settled"`
	SkillInstalled       bool   `json:"skill_installed"`
	ConnectorReady       bool   `json:"connector_ready"`
	ModelsAvailable      bool   `json:"models_available"`
	StepsCompleted       int    `json:"steps_completed"`
	TotalSteps           int    `json:"total_steps"`
	Ready                bool   `json:"ready"`
	FirstRequestAt       string `json:"first_request_at,omitempty"`
	TotalRequests        int64  `json:"total_requests"`
}

// myOnboardingStatus implements GET /api/v1/me/onboarding-status,
// computing onboarding checklist progress from real member activity (including pat:* calls).
func (s *Server) myOnboardingStatus(w http.ResponseWriter, r *http.Request, i Identity) error {
	ctx := r.Context()
	if err := s.ensureSkillPipelineSchema(ctx); err != nil {
		return err
	}
	nowUnix := time.Now().Unix()
	out := onboardingStatusView{TotalSteps: 5}

	// 1. Models available to member
	if grants, err := s.readModelGrant(ctx, s.DB, i.Tenant, i.Member); err == nil && len(grants.Effective) > 0 {
		out.ModelsAvailable = true
	}

	// 2. Personal API key or desktop client connected
	var keyCount, devCount int
	_ = s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM member_api_keys
		WHERE tenant=$1 AND member=$2 AND revoked=0 AND (expires_at=0 OR expires_at>$3)`,
		i.Tenant, i.Member, nowUnix).Scan(&keyCount)
	if keyCount == 0 {
		_ = s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM devices
			WHERE tenant=$1 AND member=$2 AND revoked=0`, i.Tenant, i.Member).Scan(&devCount)
	}
	out.KeyOrClientConnected = keyCount > 0 || devCount > 0

	// 3. First settled request (includes pat:* API keys and desktop devices)
	var settledCount int64
	var firstReq sql.NullInt64
	if err := s.DB.QueryRowContext(ctx, `SELECT COUNT(*), MIN(created) FROM usage_requests
		WHERE tenant=$1 AND member=$2 AND state='settled'`, i.Tenant, i.Member).Scan(&settledCount, &firstReq); err == nil {
		out.TotalRequests = settledCount
		if settledCount > 0 {
			out.FirstRequestSettled = true
			if firstReq.Valid && firstReq.Int64 > 0 {
				out.FirstRequestAt = at(firstReq.Int64)
			}
		}
	}

	// 4. Skill installed / downloaded / confirmed
	var skillEvidence int
	_ = s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM tasks
		WHERE tenant=$1 AND member=$2 AND action IN ('install','update') AND status='succeeded'`,
		i.Tenant, i.Member).Scan(&skillEvidence)
	if skillEvidence == 0 {
		_ = s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM skill_download_tickets
			WHERE tenant=$1 AND member=$2`, i.Tenant, i.Member).Scan(&skillEvidence)
	}
	if skillEvidence == 0 {
		_ = s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM manual_skill_discovery
			WHERE member=$1`, i.Member).Scan(&skillEvidence)
	}
	if skillEvidence == 0 {
		_ = s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM member_skill_installs
			WHERE tenant=$1 AND member=$2 AND installed=1`,
			i.Tenant, i.Member).Scan(&skillEvidence)
	}
	if skillEvidence == 0 {
		_ = s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit
			WHERE tenant=$1 AND actor=$2 AND action IN ('skill.download','skill.install','skill.publish','skill.client_download','skill.quick_publish','skill.client_push')`,
			i.Tenant, i.Member).Scan(&skillEvidence)
	}
	if skillEvidence == 0 {
		_ = s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM skills
			WHERE tenant=$1 AND author=$2`,
			i.Tenant, i.Member).Scan(&skillEvidence)
	}
	out.SkillInstalled = skillEvidence > 0

	// 5. Connector ready (member_connector_status='ready' OR shared enabled connectors when no per_user connector is pending)
	var readyConn int
	_ = s.DB.QueryRowContext(ctx, `SELECT COUNT(*) FROM member_connector_status s
		JOIN enterprise_connectors c ON c.id=s.connector_id AND c.tenant=s.tenant
		WHERE s.tenant=$1 AND s.member_id=$2 AND c.enabled=1 AND s.status='ready'`,
		i.Tenant, i.Member).Scan(&readyConn)
	if readyConn > 0 {
		out.ConnectorReady = true
	} else {
		var sharedEnabled, perUserEnabled int
		_ = s.DB.QueryRowContext(ctx, `SELECT
			COUNT(CASE WHEN auth_mode<>'per_user' THEN 1 END),
			COUNT(CASE WHEN auth_mode='per_user' THEN 1 END)
			FROM enterprise_connectors
			WHERE tenant=$1 AND enabled=1 AND (department='' OR department=$2)`,
			i.Tenant, i.Department).Scan(&sharedEnabled, &perUserEnabled)
		if sharedEnabled > 0 && perUserEnabled == 0 {
			out.ConnectorReady = true
		}
	}

	for _, done := range []bool{
		out.ModelsAvailable,
		out.KeyOrClientConnected,
		out.FirstRequestSettled,
		out.SkillInstalled,
		out.ConnectorReady,
	} {
		if done {
			out.StepsCompleted++
		}
	}
	out.Ready = out.ModelsAvailable && out.KeyOrClientConnected && out.FirstRequestSettled

	respond(w, http.StatusOK, out)
	return nil
}

type teamOnboardingItem struct {
	MemberID             string `json:"member_id"`
	Name                 string `json:"name"`
	DepartmentID         string `json:"department_id"`
	DepartmentName       string `json:"department_name"`
	Role                 string `json:"role"`
	KeyOrClientConnected bool   `json:"key_or_client_connected"`
	FirstRequestSettled  bool   `json:"first_request_settled"`
	SkillInstalled       bool   `json:"skill_installed"`
	ConnectorReady       bool   `json:"connector_ready"`
	StuckStage           string `json:"stuck_stage"`
	TotalRequests        int64  `json:"total_requests"`
	LastActiveAt         string `json:"last_active_at"`
}

type teamOnboardingBoard struct {
	TotalMembers           int                  `json:"total_members"`
	ReadyMembers           int                  `json:"ready_members"`
	StuckKeyCount          int                  `json:"stuck_key_count"`
	StuckFirstRequestCount int                  `json:"stuck_first_request_count"`
	StuckSkillCount        int                  `json:"stuck_skill_count"`
	Items                  []teamOnboardingItem `json:"items"`
}

func (s *Server) tenantOnboardingStatus(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Ops() && !i.DeptAdmin() {
		return denied
	}
	dept, err := i.departmentScope(r.URL.Query().Get("department_id"))
	if err != nil {
		return err
	}
	if err := s.ensureSkillPipelineSchema(r.Context()); err != nil {
		return err
	}
	// Aggregate each source separately so multiple keys, devices, and skills
	// never multiply a member's settled request count.
	rows, err := s.DB.QueryContext(r.Context(), `WITH cohort AS (
        SELECT m.id,m.name,m.role,m.department,COALESCE(d.name,'未分配部门') AS dept_name
        FROM members m LEFT JOIN departments d ON d.tenant=m.tenant AND d.id=m.department
        WHERE m.tenant=$1 AND m.active=1 AND m.role IN ('admin','dept_admin','reviewer','ops','member')
          AND ($2='' OR m.department=$2 OR ($2='unassigned' AND m.department=''))
    ), key_stats AS (
        SELECT member,COUNT(CASE WHEN revoked=0 AND (expires_at=0 OR expires_at>$3) THEN 1 END) AS connected,MAX(last_used_at) AS last_used
        FROM member_api_keys WHERE tenant=$1 GROUP BY member
    ), device_stats AS (
        SELECT member,COUNT(CASE WHEN revoked=0 THEN 1 END) AS connected,MAX(heartbeat) AS last_seen
        FROM devices WHERE tenant=$1 GROUP BY member
    ), requests AS (
        SELECT member,COUNT(*) AS total,MAX(created) AS last_request FROM usage_requests
        WHERE tenant=$1 AND state='settled' GROUP BY member
    ), evidence AS (
        SELECT member FROM tasks WHERE tenant=$1 AND action IN ('install','update') AND status='succeeded'
        UNION SELECT member FROM skill_download_tickets WHERE tenant=$1
        UNION SELECT member FROM member_skill_installs WHERE tenant=$1 AND installed=1
        UNION SELECT md.member FROM manual_skill_discovery md JOIN cohort m ON m.id=md.member
        UNION SELECT actor FROM audit WHERE tenant=$1 AND action IN ('skill.download','skill.install','skill.publish','skill.client_download','skill.quick_publish','skill.client_push')
        UNION SELECT author FROM skills WHERE tenant=$1
    ), connectors AS (
        SELECT m.id,COUNT(CASE WHEN s.status='ready' THEN 1 END) AS ready,
            COUNT(CASE WHEN c.auth_mode='per_user' THEN 1 END) AS personal
        FROM cohort m JOIN enterprise_connectors c ON c.tenant=$1 AND c.enabled=1 AND (c.department='' OR c.department=m.department)
        LEFT JOIN member_connector_status s ON s.tenant=c.tenant AND s.connector_id=c.id AND s.member_id=m.id
        GROUP BY m.id
    )
    SELECT m.id,m.name,m.department,m.dept_name,m.role,
        COALESCE(k.connected,0)+COALESCE(d.connected,0)>0,COALESCE(r.total,0),e.member IS NOT NULL,
        c.id IS NOT NULL AND (c.ready>0 OR c.personal=0),
        COALESCE(r.last_request,0),COALESCE(k.last_used,0),COALESCE(d.last_seen,0)
    FROM cohort m LEFT JOIN key_stats k ON k.member=m.id LEFT JOIN device_stats d ON d.member=m.id
    LEFT JOIN requests r ON r.member=m.id LEFT JOIN evidence e ON e.member=m.id LEFT JOIN connectors c ON c.id=m.id`,
		i.Tenant, dept, time.Now().Unix())
	if err != nil {
		return err
	}
	defer rows.Close()
	board := teamOnboardingBoard{Items: []teamOnboardingItem{}}
	for rows.Next() {
		var item teamOnboardingItem
		var lastRequest, lastKey, lastDevice int64
		if err := rows.Scan(&item.MemberID, &item.Name, &item.DepartmentID, &item.DepartmentName, &item.Role,
			&item.KeyOrClientConnected, &item.TotalRequests, &item.SkillInstalled, &item.ConnectorReady,
			&lastRequest, &lastKey, &lastDevice); err != nil {
			return err
		}
		item.FirstRequestSettled = item.TotalRequests > 0
		if last := max(lastRequest, lastKey, lastDevice); last > 0 {
			item.LastActiveAt = at(last)
		}
		switch {
		case !item.KeyOrClientConnected:
			item.StuckStage = "key"
			board.StuckKeyCount++
		case !item.FirstRequestSettled:
			item.StuckStage = "first_request"
			board.StuckFirstRequestCount++
		case !item.SkillInstalled:
			item.StuckStage = "skill"
			board.StuckSkillCount++
		default:
			item.StuckStage = "ready"
			board.ReadyMembers++
		}
		board.Items = append(board.Items, item)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	board.TotalMembers = len(board.Items)
	order := map[string]int{"key": 0, "first_request": 1, "skill": 2, "ready": 3}
	slices.SortFunc(board.Items, func(a, b teamOnboardingItem) int {
		if a.StuckStage != b.StuckStage {
			return order[a.StuckStage] - order[b.StuckStage]
		}
		if a.Name != b.Name {
			return strings.Compare(a.Name, b.Name)
		}
		return strings.Compare(a.MemberID, b.MemberID)
	})
	respond(w, http.StatusOK, board)
	return nil
}
