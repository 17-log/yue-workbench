package management

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/google/uuid"
)

const organizationSchema = `
ALTER TABLE departments ADD COLUMN version INTEGER NOT NULL DEFAULT 1;
ALTER TABLE usage_requests ADD COLUMN member_name TEXT NOT NULL DEFAULT '';
ALTER TABLE usage_requests ADD COLUMN department_id TEXT NOT NULL DEFAULT '';
ALTER TABLE usage_requests ADD COLUMN department_name TEXT NOT NULL DEFAULT '';
`

type department struct {
	ID                string `json:"id"`
	Name              string `json:"name"`
	Count             int    `json:"member_count"`
	DefaultLimitMicro int64  `json:"default_limit_micro"`
	Version           int64  `json:"version"`
}
type departmentInput struct {
	Name              string          `json:"name"`
	DefaultLimitMicro json.RawMessage `json:"default_limit_micro,omitempty"`
}

func parseDepartmentLimit(raw json.RawMessage) (int64, bool, error) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return 0, false, nil
	}
	if trimmed == "null" {
		return 0, true, nil
	}
	if strings.HasPrefix(trimmed, "\"") {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return 0, false, invalid
		}
		trimmed = strings.TrimSpace(s)
		if trimmed == "" {
			return 0, true, nil
		}
	}
	v, err := strconv.ParseInt(trimmed, 10, 64)
	if err != nil || v < 0 {
		return 0, false, invalid
	}
	return v, true, nil
}

func departmentName(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" || utf8.RuneCountInString(value) > 80 || strings.ContainsAny(value, "\r\n\x00") {
		return "", invalid
	}
	return value, nil
}
func (s *Server) departments(w http.ResponseWriter, r *http.Request, i Identity) error {
	return s.queryList(w, `SELECT d.id,d.name,d.version,d.default_limit_micro,
		(SELECT COUNT(*) FROM members m WHERE m.tenant=d.tenant AND m.department=d.id AND m.role NOT IN ('system','finance','release','support','platform','pricing')) AS member_count
		FROM departments d WHERE d.tenant=$1 AND (d.id=$2 OR $3) ORDER BY d.name,d.id LIMIT 100`, i.Tenant, i.Department, i.Admin())
}
func (s *Server) newDepartment(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	var q departmentInput
	if err := decode(w, r, &q); err != nil {
		return err
	}
	name, err := departmentName(q.Name)
	if err != nil {
		return err
	}
	defLimit, _, err := parseDepartmentLimit(q.DefaultLimitMicro)
	if err != nil {
		return err
	}
	return s.mutateStatus(w, r, i, map[string]any{"name": name, "default_limit_micro": defLimit}, http.StatusCreated, func(tx *sql.Tx) (any, error) {
		id := uuid.NewString()
		outcome, err := tx.Exec(`INSERT INTO departments(id,tenant,name,default_limit_micro) VALUES($1,$2,$3,$4) ON CONFLICT DO NOTHING`, id, i.Tenant, name, defLimit)
		if err != nil {
			return nil, err
		}
		if n, _ := outcome.RowsAffected(); n != 1 {
			return nil, conflict
		}
		return department{ID: id, Name: name, DefaultLimitMicro: defLimit, Version: 1}, audit(tx, i, "department.create", id, name)
	})
}

func matchVersion(r *http.Request) (int64, error) {
	return parseVersionTag(r.Header.Get("If-Match"))
}

func parseVersionTag(tag string) (int64, error) {
	if len(tag) < 3 || tag[0] != '"' || tag[len(tag)-1] != '"' {
		return 0, invalid
	}
	part := tag[1 : len(tag)-1]
	version, err := strconv.ParseInt(part, 10, 64)
	if err != nil || version < 1 || strconv.FormatInt(version, 10) != part {
		return 0, invalid
	}
	return version, nil
}
func currentDepartment(tx *sql.Tx, tenant, id string) (department, error) {
	out := department{ID: id}
	err := tx.QueryRow(`SELECT d.name,d.version,d.default_limit_micro,(SELECT COUNT(*) FROM members m
		WHERE m.tenant=d.tenant AND m.department=d.id AND m.role NOT IN ('system','finance','release','support','platform','pricing'))
		FROM departments d WHERE d.tenant=$1 AND d.id=$2`, tenant, id).
		Scan(&out.Name, &out.Version, &out.DefaultLimitMicro, &out.Count)
	return out, err
}
func (s *Server) renameDepartment(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	var q departmentInput
	if err := decode(w, r, &q); err != nil {
		return err
	}
	defLimit, hasLimit, err := parseDepartmentLimit(q.DefaultLimitMicro)
	if err != nil {
		return err
	}
	var name string
	if strings.TrimSpace(q.Name) != "" || !hasLimit {
		name, err = departmentName(q.Name)
		if err != nil {
			return err
		}
	}
	var version int64
	hasIfMatch := r.Header.Get("If-Match") != ""
	if hasIfMatch {
		version, err = matchVersion(r)
		if err != nil {
			return err
		}
	} else if !s.Config.SelfHosted && !hasLimit {
		return invalid
	}
	id := r.PathValue("id")
	return s.mutateOptionalIdem(w, r, i, map[string]any{"name": name, "has_limit": hasLimit, "default_limit_micro": defLimit, "version": version}, http.StatusOK, func(tx *sql.Tx) (any, error) {
		old, err := currentDepartment(tx, i.Tenant, id)
		if err != nil {
			return nil, err
		}
		if hasIfMatch && old.Version != version {
			return nil, conflict
		}
		targetName := old.Name
		if name != "" {
			targetName = name
		}
		targetLimit := old.DefaultLimitMicro
		if hasLimit {
			targetLimit = defLimit
		}
		if targetName != old.Name {
			var duplicate bool
			if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM departments WHERE tenant=$1 AND name=$2 AND id<>$3)", i.Tenant, targetName, id).Scan(&duplicate); err != nil {
				return nil, err
			}
			if duplicate {
				return nil, conflict
			}
		}
		if _, err = tx.Exec("UPDATE departments SET name=$1,default_limit_micro=$2,version=version+1 WHERE id=$3 AND tenant=$4", targetName, targetLimit, id, i.Tenant); err != nil {
			return nil, err
		}
		return department{ID: id, Name: targetName, Count: old.Count, DefaultLimitMicro: targetLimit, Version: old.Version + 1},
			audit(tx, i, "department.rename", id, j(map[string]any{"before": old.Name, "after": targetName, "default_limit_micro": targetLimit}))
	})
}

func initMemberBudgetWithDept(tx *sql.Tx, tenant, member, departmentID string, explicitCapMicro *int64) error {
	if explicitCapMicro != nil {
		_, err := tx.Exec(`
			INSERT INTO member_caps(tenant, member, cap, version) VALUES($1, $2, $3, 1)
			ON CONFLICT(tenant, member) DO UPDATE SET cap=excluded.cap, version=member_caps.version+1`,
			tenant, member, *explicitCapMicro)
		return err
	}
	if departmentID != "" {
		var deptCap int64
		err := tx.QueryRow("SELECT default_limit_micro FROM departments WHERE tenant=$1 AND id=$2", tenant, departmentID).Scan(&deptCap)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if deptCap > 0 {
			_, err := tx.Exec(`
				INSERT INTO member_caps(tenant, member, cap, version) VALUES($1, $2, $3, 1)
				ON CONFLICT(tenant, member) DO UPDATE SET cap=excluded.cap`,
				tenant, member, deptCap)
			return err
		}
	}
	return initNewMemberBudget(tx, tenant, member)
}
func (s *Server) deleteDepartment(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	version, err := matchVersion(r)
	if err != nil {
		return err
	}
	id := r.PathValue("id")
	return s.mutateStatus(w, r, i, map[string]int64{"version": version}, http.StatusNoContent, func(tx *sql.Tx) (any, error) {
		d, err := currentDepartment(tx, i.Tenant, id)
		if err != nil {
			return nil, err
		}
		if d.Version != version {
			return nil, conflict
		}
		var referenced bool
		if err = tx.QueryRow("SELECT EXISTS(SELECT 1 FROM skills s WHERE s.tenant=$1 AND (s.department=$2 OR EXISTS(SELECT 1 FROM skill_department_grants g WHERE g.skill=s.id AND g.department=$2)))", i.Tenant, id).Scan(&referenced); err != nil {
			return nil, err
		}
		if d.Count != 0 || referenced {
			return nil, fault{409, "DEPARTMENT_IN_USE", "先迁移部门成员和受部门限制的技能"}
		}
		if _, err = tx.Exec("DELETE FROM departments WHERE tenant=$1 AND id=$2", i.Tenant, id); err != nil {
			return nil, err
		}
		return nil, audit(tx, i, "department.delete", id, d.Name)
	})
}
