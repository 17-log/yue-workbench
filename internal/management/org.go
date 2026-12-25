package management

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/17-log/yue-workbench/internal/ledger"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

func (s *Server) members(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	return s.queryList(w, "SELECT m.id AS member_id,m.name AS display_name,COALESCE(m.username,'') AS username,m.role,m.active,m.department AS department_id,COALESCE(c.version,1) AS budget_version,COALESCE(u.email,'') AS email FROM members m LEFT JOIN member_caps c ON c.tenant=m.tenant AND c.member=m.id LEFT JOIN membership_identities i ON i.tenant=m.tenant AND i.member=m.id LEFT JOIN users u ON u.id=i.user_id WHERE m.tenant=$1 AND m.role NOT IN ('system','finance','release','support','platform','pricing') ORDER BY m.name LIMIT 100", i.Tenant)
}
func (s *Server) invite(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	var q struct {
		Name       string `json:"name"`
		Username   string `json:"username"`
		Code       string `json:"code"`
		Password   string `json:"password"`
		Role       string `json:"role"`
		Department string `json:"department_id"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	q.Name = strings.TrimSpace(q.Name)
	directCode := q.Code
	if directCode == "" {
		directCode = q.Password
	}
	if directCode != "" && (len(directCode) < s.minLoginCodeLength() || len(directCode) > 256) {
		return invalid
	}
	if q.Name == "" || len(q.Name) > 180 || (q.Role != "member" && q.Role != "dept_admin" && q.Role != "reviewer" && q.Role != "ops") {
		return invalid
	}
	// The invitation secret is shown only at creation. It is never stored in an idempotency result.
	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s.lockPortal(r, tx, i); err != nil {
		return err
	}
	if err = verifyDepartment(tx, i.Tenant, q.Department); err != nil {
		return err
	}
	uname, err := deriveDefaultUsername(tx, i.Tenant, q.Username, "")
	if err != nil {
		return err
	}
	id, member, token := uuid.NewString(), uuid.NewString(), protocol.Token()
	activeFlag := 0
	pwHash := ""
	if directCode != "" {
		activeFlag = 1
		pwHash = memberPasswordHash(member, directCode)
	}
	if _, err = tx.Exec("INSERT INTO members(id,tenant,name,username,login,password_hash,role,department,active,created_at) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)",
		member, i.Tenant, q.Name, uname, nil, pwHash, q.Role, q.Department, activeFlag, time.Now().Unix()); err != nil {
		return err
	}
	if err = initMemberBudgetWithDept(tx, i.Tenant, member, q.Department, nil); err != nil {
		return err
	}
	if directCode == "" {
		if _, err = tx.Exec("INSERT INTO invites VALUES($1,$2,$3,$4,$5)", id, i.Tenant, member, protocol.SHA([]byte(token)), time.Now().Add(7*24*time.Hour).Unix()); err != nil {
			return err
		}
	}
	if err = audit(tx, i, "member.invite", member, q.Role); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	respond(w, 201, map[string]string{"member_id": member, "invitation_url": s.Config.PublicURL + "/#invite=" + token})
	return nil
}
func (s *Server) acceptInvite(w http.ResponseWriter, r *http.Request) error {
	if !s.validOrigin(r) {
		return denied
	}
	var q struct {
		Invite   string `json:"invite"`
		Token    string `json:"token"`
		Code     string `json:"code"`
		Password string `json:"password"`
		Username string `json:"username"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	if q.Invite == "" {
		q.Invite = q.Token
	}
	if q.Code == "" {
		q.Code = q.Password
	}
	minLen := s.minLoginCodeLength()
	if len(q.Code) < minLen || len(q.Code) > 256 || !challengePattern.MatchString(q.Invite) {
		return invalid
	}
	uname, ok := normalizeUsername(q.Username)
	if !ok {
		return invalid
	}
	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	tokenHash := protocol.SHA([]byte(q.Invite))
	claim, err := findInvite(tx, tokenHash, time.Now().Unix())
	if err != nil {
		return err
	}
	if err = s.dialect.Lock(r.Context(), tx, "tenant", claim.Tenant); err != nil {
		return err
	}
	if current, err := findInvite(tx, tokenHash, time.Now().Unix()); err != nil || current != claim {
		if err != nil {
			return err
		}
		return conflict
	}
	member := claim.Member
	if uname != "" {
		var unameTaken bool
		if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM members WHERE tenant=$1 AND LOWER(username)=$2 AND id<>$3)", claim.Tenant, uname, member).Scan(&unameTaken); err != nil {
			return err
		}
		if unameTaken {
			return fault{409, "USERNAME_CONFLICT", "该登录账号已被企业内其他成员占用"}
		}
	}
	pwHash := memberPasswordHash(member, q.Code)
	if uname != "" {
		if _, err = tx.Exec("UPDATE members SET login=NULL,password_hash=$1,username=$2,active=1,record_version=record_version+1 WHERE id=$3", pwHash, uname, member); err != nil {
			return err
		}
	} else {
		if _, err = tx.Exec("UPDATE members SET login=NULL,password_hash=$1,active=1,record_version=record_version+1 WHERE id=$2", pwHash, member); err != nil {
			return err
		}
	}
	if err = redeemInvite(tx, claim); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	return s.session(w, r.Context(), member)
}

type inviteClaim struct {
	ID, Member, Tenant, User, Email string
}

func findInvite(tx *sql.Tx, hash string, now int64) (inviteClaim, error) {
	var claim inviteClaim
	err := tx.QueryRow(`SELECT v.id,v.member,v.tenant,i.user_id,u.email FROM email_invitations v
		JOIN members m ON m.id=v.member AND m.tenant=v.tenant
		JOIN membership_identities i ON i.member=v.member AND i.tenant=v.tenant
		JOIN users u ON u.id=i.user_id JOIN tenants t ON t.id=v.tenant
		WHERE v.token_hash=$1 AND v.expires>$2 AND v.state='pending' AND t.active=1 AND m.active=0 AND m.login IS NULL`,
		hash, now).Scan(&claim.ID, &claim.Member, &claim.Tenant, &claim.User, &claim.Email)
	if errors.Is(err, sql.ErrNoRows) {
		err = tx.QueryRow(`SELECT v.id,v.member,v.tenant FROM invites v JOIN tenants t ON t.id=v.tenant
			JOIN members m ON m.id=v.member AND m.tenant=v.tenant
			WHERE v.token=$1 AND v.expires>$2 AND t.active=1 AND m.login IS NULL AND m.active=0`, hash, now).
			Scan(&claim.ID, &claim.Member, &claim.Tenant)
	}
	return claim, err
}

func redeemInvite(tx *sql.Tx, claim inviteClaim) error {
	var err error
	if claim.User == "" {
		_, err = tx.Exec("DELETE FROM invites WHERE id=$1 AND tenant=$2", claim.ID, claim.Tenant)
	} else {
		_, err = tx.Exec("UPDATE email_invitations SET state='accepted' WHERE id=$1 AND tenant=$2", claim.ID, claim.Tenant)
	}
	if err != nil {
		return err
	}
	return audit(tx, Identity{Tenant: claim.Tenant, Member: claim.Member}, "member.invite_redeem", claim.Member, claim.ID)
}

func verifyDepartment(tx *sql.Tx, tenant, department string) error {
	if department == "" {
		return nil
	}
	var id string
	return tx.QueryRow("SELECT id FROM departments WHERE id=$1 AND tenant=$2", department, tenant).Scan(&id)
}
func (s *Server) updateMember(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	var q struct {
		Active     *bool   `json:"active"`
		Department *string `json:"department_id"`
		Role       *string `json:"role"`
		Username   *string `json:"username"`
		LoginCode  *string `json:"login_code"`
		Reason     string  `json:"reason"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	if q.Active == nil && q.Department == nil && q.Role == nil && q.Username == nil && q.LoginCode == nil {
		return invalid
	}
	var newRole string
	if q.Role != nil {
		switch strings.ToLower(strings.TrimSpace(*q.Role)) {
		case "member", "reviewer", "ops", "admin", "dept_admin":
			newRole = strings.ToLower(strings.TrimSpace(*q.Role))
		default:
			return invalid
		}
	}
	var newUsername string
	if q.Username != nil {
		var ok bool
		newUsername, ok = normalizeUsername(*q.Username)
		if !ok {
			return invalid
		}
	}
	if q.LoginCode != nil {
		if len(*q.LoginCode) < s.minLoginCodeLength() || len(*q.LoginCode) > 256 {
			return invalid
		}
	}
	id := r.PathValue("id")
	if id == i.Member && (q.Active != nil || (q.Role != nil && newRole != i.Role)) {
		return denied
	}
	digestIn := q
	digestIn.LoginCode = nil
	return s.mutate(w, r, i, digestIn, func(tx *sql.Tx) (any, error) {
		var role, department, curUsername string
		var login sql.NullString
		var pwHash string
		var active, enrollmentComplete bool
		if err := tx.QueryRow(`SELECT role,department,COALESCE(username,''),login,password_hash,active, EXISTS(SELECT 1 FROM membership_identities i JOIN users u ON u.id=i.user_id
			WHERE i.member=members.id AND u.oidc_subject IS NOT NULL AND (
				EXISTS(SELECT 1 FROM email_invitations e WHERE e.member=i.member AND e.state='accepted') OR
				NOT EXISTS(SELECT 1 FROM email_invitations e WHERE e.member=i.member))) FROM members WHERE id=$1 AND tenant=$2 AND role NOT IN ('system','finance','release','support','platform','pricing')`, id, i.Tenant).Scan(&role, &department, &curUsername, &login, &pwHash, &active, &enrollmentComplete); err != nil {
			return nil, err
		}
		wasActive, oldDepartment, oldUsername, oldRole := active, department, curUsername, role
		if q.Active != nil {
			if !login.Valid && pwHash == "" && !enrollmentComplete && !active && q.LoginCode == nil {
				return nil, conflict
			}
			active = *q.Active
		}
		if q.Department != nil {
			if err := verifyDepartment(tx, i.Tenant, *q.Department); err != nil {
				return nil, err
			}
			department = *q.Department
		}
		if q.Role != nil {
			role = newRole
		}
		if q.Username != nil {
			if newUsername != "" {
				var dup bool
				if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM members WHERE tenant=$1 AND LOWER(username)=$2 AND id<>$3)", i.Tenant, newUsername, id).Scan(&dup); err != nil {
					return nil, err
				}
				if dup {
					return nil, fault{409, "USERNAME_CONFLICT", "该登录账号已被企业内其他成员占用"}
				}
			}
			curUsername = newUsername
		}
		if q.LoginCode != nil {
			code := *q.LoginCode
			pwHash = memberPasswordHash(id, code)
			if _, err := tx.Exec("UPDATE members SET login=NULL,password_hash=$1,active=1 WHERE id=$2", pwHash, id); err != nil {
				return nil, err
			}
			active = true
		}
		if _, err := tx.Exec("UPDATE members SET active=CASE WHEN $1 THEN 1 ELSE 0 END,department=$2,username=$3,role=$4,record_version=record_version+1 WHERE id=$5", active, department, curUsername, role, id); err != nil {
			return nil, err
		}
		if q.Department != nil && department != "" && department != oldDepartment {
			var hasExplicitCap bool
			if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM member_caps WHERE tenant=$1 AND member=$2)", i.Tenant, id).Scan(&hasExplicitCap); err == nil && !hasExplicitCap {
				_ = initMemberBudgetWithDept(tx, i.Tenant, id, department, nil)
			}
		}
		if !active && q.Active != nil {
			for _, stmt := range []string{
				"DELETE FROM sessions WHERE member=$1",
				"DELETE FROM model_credentials WHERE device IN (SELECT id FROM devices WHERE member=$1)",
				"UPDATE member_api_keys SET revoked=1 WHERE member=$1",
				"UPDATE devices SET revoked=1 WHERE member=$1",
				"UPDATE tasks SET resource_version=resource_version+1,cancel=1,status=CASE WHEN status='queued' THEN 'canceled' ELSE status END WHERE member=$1 AND status IN ('queued','leased','waiting_user','running')",
			} {
				if _, err := tx.Exec(stmt, id); err != nil {
					return nil, err
				}
			}
		}
		var changes []auditChange
		if q.Active != nil {
			changes = append(changes, auditBool("active", wasActive, active))
		}
		if q.Department != nil {
			changes = append(changes, auditField("department_id", oldDepartment, department))
		}
		if q.Username != nil && oldUsername != curUsername {
			changes = append(changes, auditField("username", oldUsername, curUsername))
		}
		if q.Role != nil && oldRole != role {
			changes = append(changes, auditField("role", oldRole, role))
		}
		return map[string]any{"active": active, "department_id": department, "username": curUsername, "role": role},
			auditMutation(tx, w, i, "member.update", "member", id, q.Reason, changes...)
	})
}
func (s *Server) queryList(w http.ResponseWriter, q string, args ...any) error {
	rows, err := s.DB.Query(q, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return err
	}
	var items []map[string]any
	for rows.Next() {
		values := make([]any, len(columns))
		pointers := make([]any, len(columns))
		for n := range values {
			pointers[n] = &values[n]
		}
		if err = rows.Scan(pointers...); err != nil {
			return err
		}
		item := make(map[string]any)
		for n, column := range columns {
			value := values[n]
			if strings.HasSuffix(column, "_micro_cny") && value != nil {
				value = strconv.FormatInt(value.(int64), 10)
			}
			if column == "created" {
				value = at(value.(int64))
			}
			item[column] = value
		}
		items = append(items, item)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	list(w, items)
	return nil
}

func capValue(raw *string) (any, error) {
	if raw == nil {
		return nil, nil
	}
	value, err := strconv.ParseInt(*raw, 10, 64)
	if err != nil || value < 0 || strconv.FormatInt(value, 10) != *raw {
		return nil, invalid
	}
	return value, nil
}
func amount(x int64) string { return strconv.FormatInt(x, 10) }
func (s *Server) wallet(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() && i.Role != "finance" {
		return denied
	}
	var posted, reserved, spent, periodReserved, version int64
	var cap sql.NullInt64
	period := billingMonth(time.Now(), i.billingLocation())
	err := s.DB.QueryRowContext(r.Context(), "SELECT w.posted,w.reserved,"+ledger.EffectiveCap("w.cap")+
		",COALESCE(p.spent,0),COALESCE(p.reserved,0),w.version FROM wallets w"+
		" LEFT JOIN periods p ON p.tenant=w.tenant AND p.subject='tenant' AND p.month=$1"+
		ledger.BudgetRuleJoin("w.tenant", "'tenant'", "$1")+"WHERE w.tenant=$2", period, i.Tenant).
		Scan(&posted, &reserved, &cap, &spent, &periodReserved, &version)
	if err != nil {
		return err
	}
	var ceiling any
	if cap.Valid {
		ceiling = amount(cap.Int64)
	}
	pendingReqs := countPendingBudgetRequests(r.Context(), s.DB, i.Tenant, time.Now(), i.billingLocation())
	respond(w, 200, map[string]any{
		"posted_balance_micro_cny":  amount(posted),
		"reserved_micro_cny":        amount(reserved),
		"available_micro_cny":       amount(posted - reserved),
		"limit_micro_cny":           ceiling,
		"settled_micro_cny":         amount(spent),
		"period_reserved_micro_cny": amount(periodReserved),
		"month":                     period,
		"version":                   version,
		"pending_budget_requests":   pendingReqs,
	})
	return nil
}

func (s *Server) reallocateBudget(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() && i.Role != "finance" {
		return denied
	}
	var q struct {
		FromMember  string          `json:"from_member_id"`
		ToMember    string          `json:"to_member_id"`
		AmountMicro json.RawMessage `json:"amount_micro"`
		Reason      string          `json:"reason"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	delta, err := parseSignedMicroRaw(q.AmountMicro)
	if err != nil || delta <= 0 || !validUUID(q.FromMember) || !validUUID(q.ToMember) || q.FromMember == q.ToMember {
		return invalid
	}
	reason := strings.TrimSpace(q.Reason)
	if reason == "" {
		reason = "闲置额度调配"
	}
	if !bounded(reason, 1000) {
		return invalid
	}

	return s.mutateOptionalIdem(w, r, i, map[string]any{"from": q.FromMember, "to": q.ToMember, "amount_micro": delta, "reason": reason}, http.StatusOK, func(tx *sql.Tx) (any, error) {
		ctx := r.Context()
		start := budgetStart(time.Now(), currentBudgetPeriod, i.billingLocation())
		fromBefore, err := readPeriodBudget(ctx, tx, i.Tenant, q.FromMember, start)
		if err != nil {
			return nil, err
		}
		toBefore, err := readPeriodBudget(ctx, tx, i.Tenant, q.ToMember, start)
		if err != nil {
			return nil, err
		}

		resolveEffectiveLimit := func(memberID string, b periodBudget) (int64, bool) {
			if b.Limit != nil {
				v, pErr := strconv.ParseInt(*b.Limit, 10, 64)
				if pErr == nil {
					return v, true
				}
			}
			var deptCap int64
			var tenantCap sql.NullInt64
			_ = tx.QueryRowContext(ctx, `
				SELECT COALESCE(d.default_limit_micro,0), t.default_member_cap
				FROM members m JOIN tenants t ON t.id=m.tenant
				LEFT JOIN departments d ON d.tenant=m.tenant AND d.id=m.department
				WHERE m.tenant=$1 AND m.id=$2`, i.Tenant, memberID).Scan(&deptCap, &tenantCap)
			if deptCap > 0 {
				return deptCap, true
			}
			if tenantCap.Valid {
				return tenantCap.Int64, true
			}
			return 0, false
		}

		fromCap, fromHasCap := resolveEffectiveLimit(q.FromMember, fromBefore)
		if !fromHasCap {
			return nil, fault{422, "SOURCE_BUDGET_UNLIMITED", "转出成员当前未设置月度上限，请先设置限额后再调配"}
		}
		fromUsed, _ := strconv.ParseInt(fromBefore.Used, 10, 64)
		fromResv, _ := strconv.ParseInt(fromBefore.Reserved, 10, 64)
		fromIdle := fromCap - fromUsed - fromResv
		if delta > fromIdle {
			return nil, fault{409, "INSUFFICIENT_IDLE_BUDGET", "转出成员当前剩余可用额度不足以调出该金额"}
		}

		toCap, toHasCap := resolveEffectiveLimit(q.ToMember, toBefore)
		if !toHasCap {
			toUsed, _ := strconv.ParseInt(toBefore.Used, 10, 64)
			toResv, _ := strconv.ParseInt(toBefore.Reserved, 10, 64)
			toCap = toUsed + toResv
		}

		newFrom := fromCap - delta
		newTo := toCap + delta
		newFromStr := amount(newFrom)
		newToStr := amount(newTo)

		fromAfter, err := s.writeBudgetRule(w, ctx, tx, i, q.FromMember, start, currentBudgetPeriod, reason, fromBefore.Version, &newFromStr, newFrom)
		if err != nil {
			return nil, err
		}
		toAfter, err := s.writeBudgetRule(w, ctx, tx, i, q.ToMember, start, currentBudgetPeriod, reason, toBefore.Version, &newToStr, newTo)
		if err != nil {
			return nil, err
		}
		if err := auditMutation(tx, w, i, "budget.reallocate", "tenant", i.Tenant, reason,
			auditField("from_member_id", "", q.FromMember),
			auditField("to_member_id", "", q.ToMember),
			auditField("amount_micro", "", amount(delta))); err != nil {
			return nil, err
		}
		return map[string]any{
			"ok":                   true,
			"amount_micro":         delta,
			"from_new_limit_micro": newFrom,
			"to_new_limit_micro":   newTo,
			"from_member":          fromAfter,
			"to_member":            toAfter,
		}, nil
	})
}
func (s *Server) updateBudgetBaseline(w http.ResponseWriter, r *http.Request, i Identity, id string, limit *string, reason string, version int64) error {
	value, err := capValue(limit)
	if err != nil {
		return err
	}
	input := struct {
		Limit   *string `json:"limit_micro_cny"`
		Reason  string  `json:"reason"`
		Version int64   `json:"version"`
	}{limit, reason, version}
	return s.mutate(w, r, i, input, func(tx *sql.Tx) (any, error) {
		if i.DeptAdmin() {
			if err := i.requireDepartmentMember(r.Context(), tx, id); err != nil {
				return nil, err
			}
		}
		var before sql.NullInt64
		action, kind, target := "budget.member", "member", id
		if id == "" {
			action, kind, target = "budget.tenant", "tenant", i.Tenant
			err := tx.QueryRow("SELECT cap FROM wallets WHERE tenant=$1 AND version=$2", i.Tenant, version).Scan(&before)
			if errors.Is(err, sql.ErrNoRows) {
				return nil, conflict
			}
			if err != nil {
				return nil, err
			}
			res, err := tx.Exec("UPDATE wallets SET cap=$1,version=version+1 WHERE tenant=$2 AND version=$3", value, i.Tenant, version)
			if err != nil {
				return nil, err
			}
			if n, _ := res.RowsAffected(); n != 1 {
				return nil, conflict
			}
		} else {
			var err error
			before, err = setMemberCap(tx, i.Tenant, id, value, version)
			if err != nil {
				return nil, err
			}
		}
		return map[string]any{"limit_micro_cny": limit, "version": version + 1},
			auditMutation(tx, w, i, action, kind, target, reason, auditChange{"limit_micro_cny", auditLimit(before), limit})
	})
}
func setMemberCap(tx *sql.Tx, tenant, member string, value any, expected int64) (sql.NullInt64, error) {
	var version int64
	var before sql.NullInt64
	err := tx.QueryRow(`SELECT c.cap,COALESCE(c.version,1) FROM members m LEFT JOIN member_caps c ON c.tenant=m.tenant AND c.member=m.id WHERE m.id=$1 AND m.tenant=$2 AND m.role NOT IN ('system','finance','release','support','platform','pricing')`, member, tenant).Scan(&before, &version)
	if err != nil {
		return before, err
	}
	if expected > 0 && expected != version {
		return before, conflict
	}
	_, err = tx.Exec("INSERT INTO member_caps(tenant,member,cap,version) VALUES($1,$2,$3,$4) ON CONFLICT(tenant,member) DO UPDATE SET cap=excluded.cap,version=excluded.version", tenant, member, value, version+1)
	return before, err
}
