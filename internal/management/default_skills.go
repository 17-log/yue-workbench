package management

import (
	"context"
	"database/sql"
	"net/http"
	"slices"
	"strings"
)

const defaultSkillsSchema = `
ALTER TABLE tenants ADD COLUMN default_skills_version INTEGER NOT NULL DEFAULT 1;
CREATE TABLE tenant_default_skills (
	tenant TEXT NOT NULL REFERENCES tenants(id), skill_version TEXT NOT NULL REFERENCES skill_versions(id),
	position INTEGER NOT NULL,
	PRIMARY KEY(tenant,skill_version), UNIQUE(tenant,position)
);
CREATE INDEX skill_versions_published_listing ON skill_versions(skill,state,created);
`

const maxDefaultSkills = 12
const defaultSkillsJoin = `JOIN tenant_default_skills d ON d.skill_version=v.id AND d.tenant=s.tenant`
const signedPublishedSkill = `s.archived=0 AND v.state='published' AND LENGTH(v.signature)>0`

type skillRows interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

type defaultSkillRecord struct {
	ID        string `json:"skill_id"`
	VersionID string `json:"skill_version_id"`
	Name      string `json:"display_name"`
	Version   string `json:"version"`
	Available bool   `json:"available"`
}

type defaultSkillSettings struct {
	Version int64                `json:"version"`
	Maximum int                  `json:"maximum"`
	Items   []defaultSkillRecord `json:"items"`
}

func readDefaultSkillSettings(ctx context.Context, db interface {
	queryer
	skillRows
}, tenant string) (defaultSkillSettings, error) {
	settings := defaultSkillSettings{Maximum: maxDefaultSkills, Items: []defaultSkillRecord{}}
	if err := db.QueryRowContext(ctx, "SELECT default_skills_version FROM tenants WHERE id=$1", tenant).Scan(&settings.Version); err != nil {
		return settings, err
	}
	rows, err := db.QueryContext(ctx, "SELECT s.id,v.id,s.name,v.version,COALESCE("+signedPublishedSkill+",FALSE) FROM skills s"+
		" JOIN skill_versions v ON v.skill=s.id "+defaultSkillsJoin+" WHERE d.tenant=$1 ORDER BY d.position", tenant)
	if err != nil {
		return settings, err
	}
	defer rows.Close()
	for rows.Next() {
		var item defaultSkillRecord
		if err = rows.Scan(&item.ID, &item.VersionID, &item.Name, &item.Version, &item.Available); err != nil {
			return settings, err
		}
		settings.Items = append(settings.Items, item)
	}
	return settings, rows.Err()
}

func (s *Server) defaultSkillSettings(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	// Take the item list and its ETag from a single snapshot.
	ctx := r.Context()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s.lockPortal(r, tx, i); err != nil {
		return err
	}
	settings, err := readDefaultSkillSettings(ctx, tx, i.Tenant)
	if err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	respondMutation(w, 200, j(settings))
	return nil
}

func (s *Server) updateDefaultSkills(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	var input struct {
		Versions []string `json:"skill_version_ids"`
		Reason   string   `json:"reason"`
	}
	if err := decode(w, r, &input); err != nil {
		return err
	}
	input.Reason = strings.TrimSpace(input.Reason)
	if input.Versions == nil || len(input.Versions) > maxDefaultSkills || !bounded(input.Reason, 500) {
		return invalid
	}
	version, err := matchVersion(r)
	if err != nil {
		return err
	}
	return s.mutate(w, r, i, []any{input, version}, func(tx *sql.Tx) (any, error) {
		ctx := r.Context()
		settings, err := readDefaultSkillSettings(ctx, tx, i.Tenant)
		if err != nil {
			return nil, err
		}
		if version != settings.Version {
			return nil, fault{409, "VERSION_CONFLICT", "默认技能设置已变化，请刷新后重试"}
		}
		old := make([]string, 0, len(settings.Items))
		previous := make(map[string]defaultSkillRecord, len(settings.Items))
		for _, item := range settings.Items {
			old = append(old, item.VersionID)
			previous[item.VersionID] = item
		}
		if slices.Equal(old, input.Versions) {
			return settings, nil
		}
		updated := make([]defaultSkillRecord, 0, len(input.Versions))
		seen := make(map[string]bool, len(input.Versions))
		for _, id := range input.Versions {
			if !validUUID(id) {
				return nil, invalid
			}
			item, exists := previous[id]
			if !exists {
				err = tx.QueryRowContext(ctx, "SELECT s.id,v.id,s.name,v.version FROM skills s JOIN skill_versions v ON v.skill=s.id"+
					" WHERE s.tenant=$1 AND v.id=$2 AND "+signedPublishedSkill, i.Tenant, id).
					Scan(&item.ID, &item.VersionID, &item.Name, &item.Version)
				if err != nil {
					return nil, err
				}
				item.Available = true
			}
			if seen[item.ID] {
				return nil, fault{400, "DUPLICATE_DEFAULT_SKILL", "每项技能只能选定一个默认版本"}
			}
			seen[item.ID] = true
			updated = append(updated, item)
		}
		if _, err = tx.ExecContext(ctx, "DELETE FROM tenant_default_skills WHERE tenant=$1", i.Tenant); err != nil {
			return nil, err
		}
		for pos, item := range updated {
			if _, err = tx.ExecContext(ctx, "INSERT INTO tenant_default_skills(tenant,skill_version,position) VALUES($1,$2,$3)", i.Tenant, item.VersionID, pos); err != nil {
				return nil, err
			}
		}
		if _, err = tx.ExecContext(ctx, "UPDATE tenants SET default_skills_version=default_skills_version+1 WHERE id=$1", i.Tenant); err != nil {
			return nil, err
		}
		settings.Items, settings.Version = updated, version+1
		return settings, auditMutation(tx, w, i, "organization.default_skills", "tenant", i.Tenant, input.Reason,
			auditField("default_skill_version_ids", strings.Join(old, ", "), strings.Join(input.Versions, ", ")))
	})
}

func (s *Server) myDefaultSkills(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.SkillAuthor() {
		return denied
	}
	rows, err := s.DB.QueryContext(r.Context(), "SELECT "+skillTileColumns+skillTileJoins+" "+defaultSkillsJoin+
		" WHERE s.tenant=$1 AND "+signedPublishedSkill+" AND "+visibleDepartment(2)+" ORDER BY d.position",
		i.Tenant, i.Department)
	if err != nil {
		return err
	}
	defer rows.Close()
	items := make([]skillTile, 0)
	for rows.Next() {
		var item skillTile
		if err = scanSkillTile(rows, &item); err != nil {
			return err
		}
		items = append(items, item)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	respond(w, 200, map[string]any{"items": items})
	return nil
}

func defaultSkillReferences(ctx context.Context, db skillRows, i Identity, releaseSkills map[string]bool) ([]string, error) {
	rows, err := db.QueryContext(ctx, `SELECT s.id,v.id FROM skills s JOIN skill_versions v ON v.skill=s.id `+defaultSkillsJoin+
		" WHERE s.tenant=$1 AND "+signedPublishedSkill+" AND "+visibleDepartment(2), i.Tenant, i.Department)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var skill, id string
		if err = rows.Scan(&skill, &id); err != nil {
			return nil, err
		}
		if !releaseSkills[skill] {
			ids = append(ids, id)
		}
	}
	return ids, rows.Err()
}

func (s *Server) defaultSkillOptions(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	return s.searchSkillList(w, r, i, true, true)
}
