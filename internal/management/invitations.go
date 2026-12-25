package management

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/csv"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/mail"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

const identitySchema = `
CREATE TABLE IF NOT EXISTS users (
	id TEXT PRIMARY KEY,
	email TEXT NOT NULL UNIQUE,
	oidc_issuer TEXT,
	oidc_subject TEXT,
	UNIQUE(oidc_issuer,oidc_subject)
);
CREATE TABLE IF NOT EXISTS membership_identities (
	tenant TEXT NOT NULL REFERENCES tenants(id),
	user_id TEXT NOT NULL REFERENCES users(id),
	member TEXT NOT NULL UNIQUE REFERENCES members(id),
	PRIMARY KEY(tenant,user_id)
);
CREATE TABLE IF NOT EXISTS email_invitations (
	id TEXT PRIMARY KEY,
	tenant TEXT NOT NULL REFERENCES tenants(id),
	member TEXT NOT NULL REFERENCES members(id),
	token_hash TEXT NOT NULL UNIQUE,
	state TEXT NOT NULL,
	created INTEGER NOT NULL,
	expires INTEGER NOT NULL,
	delivery_status TEXT NOT NULL DEFAULT 'queued'
);
CREATE INDEX IF NOT EXISTS email_invites_member ON email_invitations(tenant,member,state);
CREATE TABLE IF NOT EXISTS member_import_previews (
	id TEXT PRIMARY KEY,
	tenant TEXT NOT NULL REFERENCES tenants(id),
	actor TEXT NOT NULL REFERENCES members(id),
	members TEXT NOT NULL,
	expires INTEGER NOT NULL,
	consumed INTEGER NOT NULL DEFAULT 0
);
CREATE INDEX IF NOT EXISTS member_import_expiry ON member_import_previews(expires);
`

type inviteInput struct {
	Email             string   `json:"email"`
	Username          string   `json:"username,omitempty"`
	Name              string   `json:"display_name"`
	Department        *string  `json:"department_id"`
	DepartmentName    string   `json:"department,omitempty"`
	Roles             []string `json:"roles"`
	MonthlyLimitCNY   string   `json:"monthly_limit_cny,omitempty"`
	MonthlyLimitMicro *int64   `json:"monthly_limit_micro,omitempty"`
}
type invitation struct {
	ID       string `json:"id"`
	Email    string `json:"email"`
	Status   string `json:"status"`
	Expiry   string `json:"expires_at"`
	Delivery string `json:"delivery_status"`
}
type importRow struct {
	Number int     `json:"row"`
	Email  string  `json:"email"`
	Result string  `json:"result"`
	Error  *string `json:"error_code"`
}
type importPreview struct {
	ID        string      `json:"id"`
	Expiry    string      `json:"expires_at"`
	Valid     int         `json:"valid_count"`
	Conflicts int         `json:"conflict_count"`
	Rows      []importRow `json:"rows"`
}
type importResult struct {
	Created     int      `json:"created"`
	Skipped     int      `json:"skipped"`
	Failed      int      `json:"failed"`
	Invitations []string `json:"invitation_ids"`
}

func normalizedEmail(value string) (string, bool) {
	value = strings.ToLower(strings.TrimSpace(value))
	if len(value) == 0 || len(value) > 254 || strings.ContainsAny(value, "\r\n\t <>") {
		return value, false
	}
	addr, err := mail.ParseAddress(value)
	if err != nil || addr.Address != value || addr.Name != "" {
		return value, false
	}
	local, domain, valid := strings.Cut(value, "@")
	return value, valid && local != "" && strings.Contains(domain, ".") && !strings.HasPrefix(domain, ".") && !strings.HasSuffix(domain, ".")
}
func mapImportRole(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "tenant_admin", "admin", "管理员", "企业管理员":
		return "tenant_admin", true
	case "dept_admin", "department_admin", "部门管理员":
		return "dept_admin", true
	case "ops", "gateway_ops", "运维", "运维员", "渠道运维":
		return "ops", true
	case "skill_reviewer", "reviewer", "审核员", "技能审核员":
		return "skill_reviewer", true
	case "member", "员工", "普通成员", "企业成员":
		return "member", true
	default:
		return "", false
	}
}

func parseCNYToMicro(raw string) (int64, bool) {
	raw = strings.TrimSpace(strings.TrimPrefix(strings.TrimSuffix(strings.TrimSpace(raw), "元"), "¥"))
	if raw == "" {
		return 0, false
	}
	r, ok := new(big.Rat).SetString(raw)
	if !ok || r.Sign() < 0 {
		return 0, false
	}
	r.Mul(r, big.NewRat(1_000_000, 1))
	r.Add(r, big.NewRat(1, 2))
	quo := new(big.Int).Quo(r.Num(), r.Denom())
	if !quo.IsInt64() {
		return 0, false
	}
	return quo.Int64(), true
}

func (q inviteInput) role() (string, bool) {
	var role string
	seen := map[string]bool{}
	for _, rawRole := range q.Roles {
		r, ok := mapImportRole(rawRole)
		if !ok || seen[r] {
			return "", false
		}
		seen[r] = true
		switch r {
		case "tenant_admin":
			role = "admin"
		case "ops":
			if role != "admin" {
				role = "ops"
			}
		case "dept_admin":
			if role != "admin" && role != "ops" {
				role = "dept_admin"
			}
		case "skill_reviewer":
			if role != "admin" && role != "ops" && role != "dept_admin" {
				role = "reviewer"
			}
		case "member":
			if role == "" {
				role = "member"
			}
		}
	}
	return role, role != ""
}
func (q inviteInput) dept() string {
	if q.Department == nil {
		return ""
	}
	return *q.Department
}
func (q *inviteInput) normalize() string {
	var valid bool
	q.Email, valid = normalizedEmail(q.Email)
	q.Name = strings.TrimSpace(q.Name)
	q.DepartmentName = strings.TrimSpace(q.DepartmentName)
	if !valid {
		return "INVALID_EMAIL"
	}
	if u, ok := normalizeUsername(q.Username); !ok {
		return "INVALID_USERNAME"
	} else {
		q.Username = u
	}
	if q.Name == "" || utf8.RuneCountInString(q.Name) > 120 || strings.ContainsAny(q.Name, "\r\n\x00") {
		return "INVALID_DISPLAY_NAME"
	}
	if _, ok := q.role(); !ok {
		return "INVALID_ROLES"
	}
	if q.dept() != "" {
		if _, err := uuid.Parse(q.dept()); err != nil {
			// Allow department name passed in department_id when non-UUID
			if q.DepartmentName == "" {
				q.DepartmentName = q.dept()
				empty := ""
				q.Department = &empty
			} else {
				return "INVALID_DEPARTMENT"
			}
		}
	}
	if q.DepartmentName != "" {
		if _, err := departmentName(q.DepartmentName); err != nil {
			return "INVALID_DEPARTMENT"
		}
	}
	if strings.TrimSpace(q.MonthlyLimitCNY) != "" {
		microVal, ok := parseCNYToMicro(q.MonthlyLimitCNY)
		if !ok {
			return "INVALID_MONTHLY_LIMIT"
		}
		q.MonthlyLimitMicro = &microVal
	}
	return ""
}

func resolveOrCreateDepartment(tx *sql.Tx, tenant string, q *inviteInput, createIfMissing bool) error {
	if q.dept() != "" {
		return verifyDepartment(tx, tenant, q.dept())
	}
	if q.DepartmentName == "" {
		return nil
	}
	name, err := departmentName(q.DepartmentName)
	if err != nil {
		return err
	}
	var id string
	err = tx.QueryRow("SELECT id FROM departments WHERE tenant=$1 AND LOWER(name)=LOWER($2)", tenant, name).Scan(&id)
	if err == nil {
		q.Department = &id
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	if !createIfMissing {
		return nil
	}
	newID := uuid.NewString()
	if _, err := tx.Exec("INSERT INTO departments(id,tenant,name) VALUES($1,$2,$3) ON CONFLICT(tenant,name) DO NOTHING", newID, tenant, name); err != nil {
		return err
	}
	if err := tx.QueryRow("SELECT id FROM departments WHERE tenant=$1 AND LOWER(name)=LOWER($2)", tenant, name).Scan(&id); err != nil {
		return err
	}
	q.Department = &id
	return nil
}

func inspectImport(tx *sql.Tx, tenant string, inputs []inviteInput) ([]importRow, error) {
	seen := make(map[string]bool, len(inputs))
	seenUsernames := make(map[string]bool, len(inputs))
	rows := make([]importRow, 0, len(inputs))
	for n := range inputs {
		q := &inputs[n]
		code := q.normalize()
		result := "invalid"
		var prior string
		if code == "" && seen[q.Email] {
			code = "DUPLICATE_IMPORT_EMAIL"
		}
		if code == "" && q.Username != "" {
			if seenUsernames[q.Username] {
				code = "DUPLICATE_IMPORT_USERNAME"
			} else {
				var taken bool
				if err := tx.QueryRow("SELECT EXISTS(SELECT 1 FROM members WHERE tenant=$1 AND LOWER(username)=$2)", tenant, q.Username).Scan(&taken); err != nil {
					return nil, err
				}
				if taken {
					code = "USERNAME_CONFLICT"
				} else {
					seenUsernames[q.Username] = true
				}
			}
		}
		if code == "" {
			seen[q.Email] = true
			if q.dept() != "" {
				err := verifyDepartment(tx, tenant, q.dept())
				if errors.Is(err, sql.ErrNoRows) {
					code = "DEPARTMENT_NOT_FOUND"
				} else if err != nil {
					return nil, err
				}
			} else if q.DepartmentName != "" {
				if err := resolveOrCreateDepartment(tx, tenant, q, false); err != nil {
					return nil, err
				}
			}
		}
		if code == "" {
			err := tx.QueryRow(`SELECT i.member FROM membership_identities i JOIN users u ON u.id=i.user_id
				WHERE i.tenant=$1 AND u.email=$2`, tenant, q.Email).Scan(&prior)
			switch {
			case err == nil:
				result = "already_exists"
				code = "MEMBER_ALREADY_EXISTS"
			case errors.Is(err, sql.ErrNoRows):
				result = "valid"
			default:
				return nil, err
			}
		}
		row := importRow{Number: n + 1, Email: q.Email, Result: result}
		if code != "" {
			row.Error = &code
		}
		rows = append(rows, row)
	}
	return rows, nil
}

func (s *Server) previewMembers(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	var q struct {
		Members    []inviteInput `json:"members"`
		CSV        string        `json:"csv"`
		CSVContent string        `json:"csv_content"`
		FileName   string        `json:"file_name"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	rawCSV := q.CSV
	if rawCSV == "" {
		rawCSV = q.CSVContent
	}
	if len(q.Members) == 0 && rawCSV != "" {
		if len(rawCSV) > 480000 {
			return invalid
		}
		parsed, err := parseMemberCSV(rawCSV)
		if err != nil {
			return err
		}
		return s.previewMemberRows(w, r, i, q, parsed)
	}
	if len(q.Members) < 1 || len(q.Members) > 500 {
		return invalid
	}
	return s.previewMemberRows(w, r, i, q, q.Members)
}
func (s *Server) previewMemberRows(w http.ResponseWriter, r *http.Request, i Identity, input any, members []inviteInput) error {
	return s.mutate(w, r, i, input, func(tx *sql.Tx) (any, error) {
		rows, err := inspectImport(tx, i.Tenant, members)
		if err != nil {
			return nil, err
		}
		preview := importPreview{ID: uuid.NewString(), Rows: rows}
		expires := time.Now().Add(30 * time.Minute).Unix()
		preview.Expiry = at(expires)
		for _, row := range rows {
			if row.Result == "valid" {
				preview.Valid++
			} else {
				preview.Conflicts++
			}
		}
		// Limit retention of expired import payloads and their email addresses.
		if _, err = tx.Exec("DELETE FROM member_import_previews WHERE tenant=$1 AND expires<=$2", i.Tenant, time.Now().Unix()); err != nil {
			return nil, err
		}
		if _, err = tx.Exec(`INSERT INTO member_import_previews(id,tenant,actor,members,expires) VALUES($1,$2,$3,$4,$5)`,
			preview.ID, i.Tenant, i.Member, j(members), expires); err != nil {
			return nil, err
		}
		return preview, nil
	})
}

func (s *Server) commitMembers(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	var q struct {
		ID   string `json:"preview_id"`
		Skip *bool  `json:"skip_conflicts"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	if q.Skip == nil && s.Config.SelfHosted {
		defaultSkip := false
		q.Skip = &defaultSkip
	}
	if _, err := uuid.Parse(q.ID); err != nil || q.Skip == nil {
		return invalid
	}
	return s.mutate(w, r, i, q, func(tx *sql.Tx) (any, error) {
		var stored string
		var consumed bool
		err := tx.QueryRow(`SELECT members,consumed FROM member_import_previews
			WHERE id=$1 AND tenant=$2 AND actor=$3 AND expires>$4`, q.ID, i.Tenant, i.Member, time.Now().Unix()).Scan(&stored, &consumed)
		if err != nil {
			return nil, err
		}
		if consumed {
			return nil, conflict
		}
		var inputs []inviteInput
		if err = json.Unmarshal([]byte(stored), &inputs); err != nil {
			return nil, err
		}
		rows, err := inspectImport(tx, i.Tenant, inputs)
		if err != nil {
			return nil, err
		}
		res := importResult{Invitations: []string{}}
		var valid []int
		for _, row := range rows {
			if row.Result == "valid" {
				valid = append(valid, row.Number-1)
			} else if !*q.Skip {
				return nil, fault{409, "IMPORT_CONFLICT", "存在无效或重复成员，请重新预览或允许跳过冲突行"}
			} else {
				res.Skipped++
			}
		}
		// Global user rows are touched in a consistent order even when different
		// enterprises import the same set of addresses simultaneously.
		sort.Slice(valid, func(a, b int) bool { return inputs[valid[a]].Email < inputs[valid[b]].Email })
		byRow := map[int]string{}
		for _, idx := range valid {
			inv, err := s.createEmailInvitation(tx, i, inputs[idx], false)
			if err != nil {
				return nil, err
			}
			byRow[idx] = inv.ID
		}
		for n := range inputs {
			if id, ok := byRow[n]; ok {
				res.Invitations = append(res.Invitations, id)
			}
		}
		res.Created = len(res.Invitations)
		if _, err = tx.Exec("UPDATE member_import_previews SET members='[]',consumed=1 WHERE id=$1", q.ID); err != nil {
			return nil, err
		}
		return res, audit(tx, i, "member.import", q.ID, j(map[string]int{"created": res.Created, "skipped": res.Skipped}))
	})
}

func (s *Server) inviteEmail(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	var q inviteInput
	if err := decode(w, r, &q); err != nil {
		return err
	}
	if code := q.normalize(); code != "" {
		return fault{422, code, "请检查邀请信息"}
	}
	return s.mutateStatus(w, r, i, q, http.StatusCreated, func(tx *sql.Tx) (any, error) {
		if err := resolveOrCreateDepartment(tx, i.Tenant, &q, true); err != nil {
			return nil, err
		}
		return s.createEmailInvitation(tx, i, q, true)
	})
}

func attachEmail(tx *sql.Tx, tenant, member, email string) error {
	userID, err := sharedUser(tx, email)
	if err != nil {
		return err
	}
	_, err = tx.Exec("INSERT INTO membership_identities(tenant,user_id,member) VALUES($1,$2,$3)", tenant, userID, member)
	return err
}
func sharedUser(tx *sql.Tx, email string) (string, error) {
	// A global identity may be invited to multiple enterprises concurrently.
	if _, err := tx.Exec("INSERT INTO users(id,email) VALUES($1,$2) ON CONFLICT(email) DO NOTHING", uuid.NewString(), email); err != nil {
		return "", err
	}
	var id string
	err := tx.QueryRow("SELECT id FROM users WHERE email=$1", email).Scan(&id)
	return id, err
}

func (s *Server) createEmailInvitation(tx *sql.Tx, i Identity, q inviteInput, resend bool) (invitation, error) {
	result := invitation{ID: uuid.NewString(), Email: q.Email, Status: "pending", Delivery: "queued"}
	if err := resolveOrCreateDepartment(tx, i.Tenant, &q, true); err != nil {
		return result, err
	}
	role, _ := q.role()
	user, err := sharedUser(tx, q.Email)
	if err != nil {
		return result, err
	}
	var member string
	var active bool
	err = tx.QueryRow(`SELECT m.id,m.active FROM membership_identities i JOIN members m ON m.id=i.member
		WHERE i.tenant=$1 AND i.user_id=$2`, i.Tenant, user).Scan(&member, &active)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		uname, uErr := deriveDefaultUsername(tx, i.Tenant, q.Username, q.Email)
		if uErr != nil {
			return result, uErr
		}
		member = uuid.NewString()
		if _, err = tx.Exec(`INSERT INTO members(id,tenant,name,username,role,department,active,created_at) VALUES($1,$2,$3,$4,$5,$6,0,$7)`,
			member, i.Tenant, q.Name, uname, role, q.dept(), time.Now().Unix()); err != nil {
			return result, err
		}
		if err = initMemberBudgetWithDept(tx, i.Tenant, member, q.dept(), q.MonthlyLimitMicro); err != nil {
			return result, err
		}
		if _, err = tx.Exec("INSERT INTO membership_identities VALUES($1,$2,$3)", i.Tenant, user, member); err != nil {
			return result, err
		}
	case err != nil:
		return result, err
	default:
		if active || !resend {
			return result, conflict
		}
		var previouslyAccepted int
		if err = tx.QueryRow("SELECT COUNT(*) FROM email_invitations WHERE tenant=$1 AND member=$2 AND state='accepted'", i.Tenant, member).Scan(&previouslyAccepted); err != nil {
			return result, err
		}
		if previouslyAccepted > 0 {
			return result, conflict
		}
		if _, err = tx.Exec("UPDATE email_invitations SET state='revoked' WHERE tenant=$1 AND member=$2 AND state='pending'", i.Tenant, member); err != nil {
			return result, err
		}
		if q.Username != "" {
			if _, err = tx.Exec("UPDATE members SET name=$1,username=$2,role=$3,department=$4,record_version=record_version+1 WHERE id=$5 AND tenant=$6", q.Name, q.Username, role, q.dept(), member, i.Tenant); err != nil {
				return result, err
			}
		} else {
			if _, err = tx.Exec("UPDATE members SET name=$1,role=$2,department=$3,record_version=record_version+1 WHERE id=$4 AND tenant=$5", q.Name, role, q.dept(), member, i.Tenant); err != nil {
				return result, err
			}
		}
		if q.MonthlyLimitMicro != nil {
			if err = initMemberBudgetWithDept(tx, i.Tenant, member, q.dept(), q.MonthlyLimitMicro); err != nil {
				return result, err
			}
		}
	}
	now := time.Now()
	expires := now.Add(7 * 24 * time.Hour).Unix()
	tokenHash := protocol.SHA([]byte(s.invitationToken(result.ID)))
	if _, err = tx.Exec(`INSERT INTO email_invitations(id,tenant,member,token_hash,state,created,expires)
		VALUES($1,$2,$3,$4,'pending',$5,$6)`, result.ID, i.Tenant, member, tokenHash, now.Unix(), expires); err != nil {
		return result, err
	}
	result.Expiry = at(expires)
	return result, audit(tx, i, "member.email_invite", member, result.ID)
}

func (s *Server) invitationToken(id string) string {
	mac := hmac.New(sha256.New, s.inviteKey)
	mac.Write([]byte("YUE member invitation v1: " + id))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func (s *Server) invitationLink(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	id := r.PathValue("id")
	var member string
	err := s.DB.QueryRow(`SELECT member FROM email_invitations
		WHERE id=$1 AND tenant=$2 AND state='pending' AND expires>$3`, id, i.Tenant, time.Now().Unix()).Scan(&member)
	if err != nil {
		return err
	}
	respond(w, 200, map[string]string{"invitation_url": s.Config.PublicURL + "/#invite=" + s.invitationToken(id)})
	return nil
}

func (s *Server) previewCSV(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	var q struct {
		CSV string `json:"csv"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	if len(q.CSV) > 480000 {
		return invalid
	}
	members, err := parseMemberCSV(q.CSV)
	if err != nil {
		return err
	}
	return s.previewMemberRows(w, r, i, q, members)
}

func canonicalCSVHeader(col string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(col)) {
	case "email", "邮箱", "企业邮箱":
		return "email", true
	case "username", "账号", "工号", "登录账号":
		return "username", true
	case "display_name", "name", "姓名", "员工姓名":
		return "display_name", true
	case "department", "部门", "部门名称":
		return "department", true
	case "department_id", "部门id", "部门编号":
		return "department_id", true
	case "role", "角色":
		return "role", true
	case "monthly_limit_cny", "月限额", "月度限额", "月限额(元)", "月限额（元）":
		return "monthly_limit_cny", true
	default:
		return "", false
	}
}

func parseMemberCSV(data string) ([]inviteInput, error) {
	if !utf8.ValidString(data) || strings.ContainsRune(data, '\x00') {
		return nil, fault{400, "CSV_ENCODING_INVALID", "名单需保存为 UTF-8 CSV"}
	}
	r := csv.NewReader(strings.NewReader(strings.TrimPrefix(data, "\uFEFF")))
	r.FieldsPerRecord = -1
	r.TrimLeadingSpace = true
	header, err := r.Read()
	if err != nil {
		return nil, fault{400, "CSV_HEADER_INVALID", "名单需包含 email/邮箱 和 display_name/姓名 表头"}
	}
	fields := map[string]int{}
	for idx, col := range header {
		key, ok := canonicalCSVHeader(col)
		if !ok {
			return nil, fault{400, "CSV_HEADER_INVALID", "支持的列为 email/邮箱、username/账号、display_name/姓名、department/部门、role/角色、monthly_limit_cny/月限额"}
		}
		if _, exists := fields[key]; exists {
			return nil, fault{400, "CSV_HEADER_INVALID", "CSV 表头包含重复列"}
		}
		fields[key] = idx
	}
	for _, key := range []string{"email", "display_name"} {
		if _, ok := fields[key]; !ok {
			return nil, fault{400, "CSV_HEADER_INVALID", "名单需包含 email/邮箱 和 display_name/姓名 表头"}
		}
	}
	var rows []inviteInput
	for {
		row, err := r.Read()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil || len(row) > len(header) {
			return nil, fault{400, "CSV_ROW_INVALID", "请检查名单逗号、引号与列数"}
		}
		if len(rows) == 500 {
			return nil, fault{400, "CSV_TOO_MANY_ROWS", "每批最多导入 500 名成员"}
		}
		value := func(key string) string {
			k, ok := fields[key]
			if !ok || k >= len(row) {
				return ""
			}
			return strings.TrimSpace(row[k])
		}
		role := value("role")
		if role == "" {
			role = "member"
		}
		dept := value("department_id")
		deptName := value("department")
		rows = append(rows, inviteInput{
			Email:           value("email"),
			Username:        value("username"),
			Name:            value("display_name"),
			Department:      &dept,
			DepartmentName:  deptName,
			Roles:           []string{role},
			MonthlyLimitCNY: value("monthly_limit_cny"),
		})
	}
	if len(rows) == 0 {
		return nil, fault{400, "CSV_EMPTY", "名单中没有成员记录"}
	}
	return rows, nil
}
func (s *Server) pendingInvitations(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	return s.queryList(w, `SELECT v.id,u.email,m2.name AS display_name,COALESCE(m2.username,'') AS username,COALESCE(d.name,'') AS department_name,v.delivery_status,v.created FROM email_invitations v
		JOIN membership_identities m ON m.member=v.member AND m.tenant=v.tenant
		JOIN members m2 ON m2.id=v.member AND m2.tenant=v.tenant
		LEFT JOIN departments d ON d.id=m2.department AND d.tenant=v.tenant
		JOIN users u ON u.id=m.user_id WHERE v.tenant=$1 AND v.state='pending' AND v.expires>$2
		ORDER BY v.created DESC,v.id LIMIT 100`, i.Tenant, time.Now().Unix())
}

func (s *Server) importTemplateCSV(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	dept1, dept2 := "研发部", "市场部"
	rows, err := s.DB.QueryContext(r.Context(), "SELECT name FROM departments WHERE tenant=$1 ORDER BY name LIMIT 2", i.Tenant)
	if err == nil {
		var names []string
		for rows.Next() {
			var n string
			if rows.Scan(&n) == nil && n != "" {
				names = append(names, n)
			}
		}
		rows.Close()
		if len(names) >= 1 {
			dept1 = names[0]
		}
		if len(names) >= 2 {
			dept2 = names[1]
		}
	}
	var buf bytes.Buffer
	buf.WriteString("\uFEFF")
	cw := csv.NewWriter(&buf)
	_ = cw.Write([]string{"email", "username", "display_name", "department", "role", "monthly_limit_cny"})
	_ = cw.Write([]string{"zhangsan@company.com", "zhangsan", "张三", dept1, "member", "200.00"})
	_ = cw.Write([]string{"lisi@company.com", "lisi", "李四", dept2, "member", "50.00"})
	cw.Flush()

	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="yue-members-import-template.csv"`)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
	return nil
}

func (s *Server) exportPendingInvitationsCSV(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	rows, err := s.DB.QueryContext(r.Context(), `
		SELECT v.id, m.name, COALESCE(m.username,''), u.email, COALESCE(d.name,''), m.role, v.expires
		FROM email_invitations v
		JOIN members m ON m.id=v.member AND m.tenant=v.tenant
		JOIN membership_identities mi ON mi.member=v.member AND mi.tenant=v.tenant
		JOIN users u ON u.id=mi.user_id
		LEFT JOIN departments d ON d.id=m.department AND d.tenant=v.tenant
		WHERE v.tenant=$1 AND v.state='pending' AND v.expires>$2
		ORDER BY v.created DESC, v.id LIMIT 500`, i.Tenant, time.Now().Unix())
	if err != nil {
		return err
	}
	defer rows.Close()

	var buf bytes.Buffer
	buf.WriteString("\uFEFF")
	cw := csv.NewWriter(&buf)
	_ = cw.Write([]string{"display_name", "username", "email", "department", "role", "invitation_url", "expires_at"})
	for rows.Next() {
		var invID, name, username, email, deptName, role string
		var expires int64
		if err := rows.Scan(&invID, &name, &username, &email, &deptName, &role, &expires); err != nil {
			return err
		}
		inviteURL := s.Config.PublicURL + "/#invite=" + s.invitationToken(invID)
		_ = cw.Write([]string{
			exportCell("display_name", name),
			exportCell("username", username),
			exportCell("email", email),
			exportCell("department", deptName),
			role,
			inviteURL,
			at(expires),
		})
	}
	if err := rows.Err(); err != nil {
		return err
	}
	cw.Flush()

	w.Header().Set("Content-Type", "text/csv; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="yue-pending-invitations.csv"`)
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(buf.Bytes())
	return nil
}
