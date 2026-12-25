package management

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

const skillCatalogSchema = `
ALTER TABLE skills ADD COLUMN category TEXT NOT NULL DEFAULT '';
ALTER TABLE skills ADD COLUMN tags TEXT NOT NULL DEFAULT '[]';
ALTER TABLE skills ADD COLUMN archived INTEGER NOT NULL DEFAULT 0;
ALTER TABLE skills ADD COLUMN record_version INTEGER NOT NULL DEFAULT 1;
ALTER TABLE skills ADD COLUMN updated_at INTEGER NOT NULL DEFAULT 0;
UPDATE skills SET updated_at=COALESCE((SELECT MAX(created) FROM skill_versions WHERE skill=skills.id),0);
CREATE TABLE skill_department_grants(
	skill TEXT NOT NULL REFERENCES skills(id),department TEXT NOT NULL REFERENCES departments(id),
	PRIMARY KEY(skill,department)
);
INSERT INTO skill_department_grants(skill,department) SELECT s.id,d.id FROM skills s JOIN departments d ON d.id=s.department AND d.tenant=s.tenant;
ALTER TABLE skill_versions ADD COLUMN record_version INTEGER NOT NULL DEFAULT 1;
ALTER TABLE skill_versions ADD COLUMN reviewer TEXT NOT NULL DEFAULT '';
ALTER TABLE skill_versions ADD COLUMN published_at INTEGER NOT NULL DEFAULT 0;
ALTER TABLE skill_versions ADD COLUMN change_notes TEXT NOT NULL DEFAULT '';
CREATE TABLE skill_version_uploads(
	id TEXT PRIMARY KEY,tenant TEXT NOT NULL REFERENCES tenants(id),member TEXT NOT NULL REFERENCES members(id),
	skill_version TEXT NOT NULL UNIQUE REFERENCES skill_versions(id),digest TEXT NOT NULL,size_bytes INTEGER NOT NULL,
	expires INTEGER NOT NULL
);
`

var catalogSlug = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)

type skillVisibility struct {
	Scope       string   `json:"scope"`
	Departments []string `json:"department_ids,omitempty"`
}
type catalogSkill struct {
	ID         string          `json:"id"`
	Slug       string          `json:"slug"`
	Name       string          `json:"display_name"`
	Summary    string          `json:"summary"`
	Category   string          `json:"category"`
	Tags       []string        `json:"tags"`
	Visibility skillVisibility `json:"visibility"`
	Author     string          `json:"author_member_id"`
	Published  *string         `json:"latest_published_version_id"`
	Archived   bool            `json:"archived"`
	Version    int64           `json:"version"`
	Updated    string          `json:"updated_at"`
	department string
}

func (i Identity) SkillAuthor() bool {
	return i.Role == "member" || i.Role == "admin" || i.Role == "dept_admin" || i.Role == "reviewer"
}

// managedDepartmentSkill matches skills strictly scoped to a single department
// so dept_admin can manage own-department skills without touching tenant-wide
// or other departments' skills.
func managedDepartmentSkill(parameter int) string {
	p := "$" + strconv.Itoa(parameter)
	return "(" + p + "<>'' AND s.department=" + p + " AND NOT EXISTS(SELECT 1 FROM skill_department_grants g WHERE g.skill=s.id AND g.department<>" + p + "))"
}

func (i Identity) canManageDepartmentSkill(c catalogSkill) bool {
	return i.DeptAdmin() && c.Visibility.Scope == "departments" && len(c.Visibility.Departments) == 1 && i.CanManageDepartment(c.Visibility.Departments[0])
}

// The legacy department column also stores the first department for a scoped
// skill. Existing records keep their visibility while further grants can be read.
func visibleDepartment(parameter int) string {
	return visibleToDepartment("$" + strconv.Itoa(parameter))
}

func visibleToDepartment(dept string) string {
	return "(s.department='' OR s.department=" + dept + " OR EXISTS(SELECT 1 FROM skill_department_grants g WHERE g.skill=s.id AND g.department=" + dept + "))"
}

func readCatalogSkill(ctx context.Context, db interface {
	queryer
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}, i Identity, id string) (catalogSkill, error) {
	var c catalogSkill
	var last sql.NullString
	var tags string
	var updated int64
	err := db.QueryRowContext(ctx, `SELECT s.id,s.slug,s.name,s.summary,s.category,s.tags,s.author,s.archived,s.record_version,s.updated_at,s.department,
		(SELECT v.id FROM skill_versions v WHERE v.skill=s.id AND v.state='published' ORDER BY v.created DESC,v.rowid DESC LIMIT 1)
		FROM skills s WHERE s.tenant=$1 AND s.id=$2 AND (s.author=$3 OR $4 OR (s.archived=0 AND (
			(`+visibleDepartment(5)+` AND ($6 OR EXISTS(SELECT 1 FROM skill_versions v WHERE v.skill=s.id AND v.state='published')))
			OR ($7 AND `+managedDepartmentSkill(5)+`))))`, i.Tenant, id, i.Member, i.Admin(),
		i.Department, i.Review(), i.DeptAdmin()).Scan(&c.ID, &c.Slug, &c.Name, &c.Summary, &c.Category, &tags, &c.Author, &c.Archived, &c.Version, &updated, &c.department, &last)
	if err != nil {
		return c, err
	}
	if err = json.Unmarshal([]byte(tags), &c.Tags); err != nil {
		return c, err
	}
	c.Updated = at(updated)
	if last.Valid {
		c.Published = &last.String
	}
	c.Visibility.Scope = "tenant"
	if c.department == "" {
		return c, nil
	}
	c.Visibility.Scope = "departments"
	rows, err := db.QueryContext(ctx, "SELECT department FROM skill_department_grants WHERE skill=$1 ORDER BY department", id)
	if err != nil {
		return c, err
	}
	defer rows.Close()
	for rows.Next() {
		var dept string
		if err = rows.Scan(&dept); err != nil {
			return c, err
		}
		c.Visibility.Departments = append(c.Visibility.Departments, dept)
	}
	if len(c.Visibility.Departments) == 0 {
		c.Visibility.Departments = []string{c.department}
	}
	return c, rows.Err()
}

func validSkillText(text string, limit int) bool {
	return bounded(text, limit*4) && utf8.RuneCountInString(text) <= limit
}

func validSkillTags(tags []string) bool {
	if tags == nil || len(tags) > 20 {
		return false
	}
	seen := map[string]bool{}
	for _, tag := range tags {
		if !validSkillText(tag, 40) || seen[tag] {
			return false
		}
		seen[tag] = true
	}
	return true
}

func (s *Server) createCatalogSkill(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.SkillAuthor() {
		return denied
	}
	var q struct {
		Slug     string   `json:"slug"`
		Name     string   `json:"display_name"`
		Summary  string   `json:"summary"`
		Category string   `json:"category"`
		Tags     []string `json:"tags"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	if len(q.Slug) > 64 || !catalogSlug.MatchString(q.Slug) || !validSkillText(q.Name, 80) || !validSkillText(q.Summary, 1024) ||
		!validSkillText(q.Category, 80) || !validSkillTags(q.Tags) {
		return invalid
	}
	return s.mutateStatus(w, r, i, q, 201, func(tx *sql.Tx) (any, error) {
		id := uuid.NewString()
		res, err := tx.Exec(`INSERT INTO skills(id,tenant,author,slug,name,summary,department,category,tags,updated_at)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10) ON CONFLICT DO NOTHING`, id, i.Tenant, i.Member, q.Slug, q.Name, q.Summary, i.Department,
			q.Category, j(q.Tags), time.Now().Unix())
		if err != nil {
			return nil, err
		}
		if count, _ := res.RowsAffected(); count != 1 {
			return nil, conflict
		}
		if i.Department != "" {
			if _, err = tx.Exec("INSERT INTO skill_department_grants(skill,department) VALUES($1,$2)", id, i.Department); err != nil {
				return nil, err
			}
		}
		if err = audit(tx, i, "skill.create", id, q.Slug); err != nil {
			return nil, err
		}
		return readCatalogSkill(r.Context(), tx, i, id)
	})
}

func (s *Server) getCatalogSkill(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.SkillAuthor() {
		return denied
	}
	c, err := readCatalogSkill(r.Context(), s.DB, i, r.PathValue("id"))
	if err != nil {
		return err
	}
	respondMutation(w, 200, j(c))
	return nil
}

func (s *Server) updateCatalogSkill(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.SkillAuthor() {
		return denied
	}
	var q struct {
		Name       *string          `json:"display_name,omitempty"`
		Summary    *string          `json:"summary,omitempty"`
		Category   *string          `json:"category,omitempty"`
		Tags       *[]string        `json:"tags,omitempty"`
		Visibility *skillVisibility `json:"visibility,omitempty"`
		Archived   *bool            `json:"archived,omitempty"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	version, err := matchVersion(r)
	if err != nil {
		return err
	}
	if q.Name == nil && q.Summary == nil && q.Category == nil && q.Tags == nil && q.Visibility == nil && q.Archived == nil {
		return invalid
	}
	if q.Name != nil && !validSkillText(*q.Name, 80) || q.Summary != nil && !validSkillText(*q.Summary, 1024) ||
		q.Category != nil && !validSkillText(*q.Category, 80) || q.Tags != nil && !validSkillTags(*q.Tags) {
		return invalid
	}
	return s.mutate(w, r, i, []any{q, version}, func(tx *sql.Tx) (any, error) {
		c, err := readCatalogSkill(r.Context(), tx, i, r.PathValue("id"))
		if err != nil {
			return nil, err
		}
		if c.Author != i.Member && !i.Admin() && !i.canManageDepartmentSkill(c) {
			return nil, denied
		}
		if c.Version != version {
			return nil, conflict
		}
		if q.Name != nil {
			c.Name = *q.Name
		}
		if q.Summary != nil {
			c.Summary = *q.Summary
		}
		if q.Category != nil {
			c.Category = *q.Category
		}
		if q.Tags != nil {
			c.Tags = *q.Tags
		}
		if q.Archived != nil {
			if *q.Archived && c.Published != nil {
				return nil, fault{409, "ACTIVE_SKILL_VERSION", "请先撤回仍在分发的技能版本"}
			}
			c.Archived = *q.Archived
		}
		if q.Visibility != nil {
			if !i.Admin() {
				return nil, denied
			}
			next := q.Visibility
			if next.Scope != "tenant" && next.Scope != "departments" || next.Scope == "tenant" && len(next.Departments) > 0 ||
				next.Scope == "departments" && !validIDList(next.Departments, 1, 100) {
				return nil, invalid
			}
			if _, err = tx.Exec("DELETE FROM skill_department_grants WHERE skill=$1", c.ID); err != nil {
				return nil, err
			}
			for _, id := range next.Departments {
				var found string
				if err = tx.QueryRow("SELECT id FROM departments WHERE id=$1 AND tenant=$2", id, i.Tenant).Scan(&found); err != nil {
					return nil, err
				}
				if _, err = tx.Exec("INSERT INTO skill_department_grants(skill,department) VALUES($1,$2)", c.ID, id); err != nil {
					return nil, err
				}
			}
			c.department = ""
			if len(next.Departments) > 0 {
				ordered := slices.Clone(next.Departments)
				slices.Sort(ordered)
				c.department = ordered[0]
			}
		}
		if _, err = tx.Exec(`UPDATE skills SET name=$1,summary=$2,category=$3,tags=$4,department=$5,archived=CASE WHEN $6 THEN 1 ELSE 0 END,
			record_version=record_version+1,updated_at=$7 WHERE id=$8`, c.Name, c.Summary, c.Category, j(c.Tags), c.department, c.Archived, time.Now().Unix(), c.ID); err != nil {
			return nil, err
		}
		if err = audit(tx, i, "skill.metadata.update", c.ID, j(q)); err != nil {
			return nil, err
		}
		return readCatalogSkill(r.Context(), tx, i, c.ID)
	})
}

func (s *Server) ownedCatalogSkills(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.SkillAuthor() {
		return denied
	}
	return s.queryList(w, `SELECT id,slug,name AS display_name,updated_at AS created FROM skills WHERE tenant=$1 AND author=$2
		AND archived=0 ORDER BY updated_at DESC,id LIMIT 100`, i.Tenant, i.Member)
}
