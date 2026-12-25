package management

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/17-log/yue-workbench/internal/database"
	"github.com/17-log/yue-workbench/protocol"
)

const skillDirectoryMedia = "application/vnd.yue.skill-directory+json"
const skillPublishedAt = "COALESCE(NULLIF(v.published_at,0),v.created)"
const skillTileColumns = `s.id,s.slug,s.name,s.summary,s.department,m.name,v.id,v.version,v.manifest,m.role='system',` + skillPublishedAt
const skillTileJoins = ` FROM skills s JOIN skill_versions v ON v.skill=s.id
	JOIN members m ON m.id=v.author AND m.tenant=s.tenant`

const skillInstallCount = `(SELECT COUNT(*) FROM member_skill_installs ic WHERE ic.tenant=s.tenant AND ic.skill=s.id AND ic.installed=1)`
const skillDefaultRank = `CASE WHEN EXISTS(SELECT 1 FROM tenant_default_skills d WHERE d.tenant=s.tenant AND d.skill_version=v.id) THEN 1 ELSE 0 END`

type skillTile struct {
	SkillRiskReport
	skillProvenance
	Category           string          `json:"category"`
	Tags               []string        `json:"tags"`
	ID                 string          `json:"skill_id"`
	Slug               string          `json:"slug"`
	Name               string          `json:"display_name"`
	Summary            string          `json:"summary"`
	Department         string          `json:"department_id"`
	Publisher          string          `json:"publisher"`
	AuthorName         string          `json:"author_name,omitempty"`
	Scenario           string          `json:"scenario,omitempty"`
	StepsPreview       []string        `json:"steps_preview,omitempty"`
	IsDefault          bool            `json:"is_default"`
	InstalledByMe      bool            `json:"installed_by_me"`
	InstallCount       int             `json:"install_count"`
	RequiredConnectors []string        `json:"required_connectors,omitempty"`
	HasOpenAIYAML      bool            `json:"has_openai_yaml"`
	TargetClients      []string        `json:"target_clients,omitempty"`
	Ed25519Sig         string          `json:"ed25519_sig,omitempty"`
	VersionID          string          `json:"skill_version_id"`
	Version            string          `json:"version"`
	Manifest           json.RawMessage `json:"manifest"`
	CreatedAt          string          `json:"created_at"`
	DocumentSample     bool            `json:"document_sample_available,omitempty"`
	created            int64
}

func scanSkillTile(row interface{ Scan(...any) error }, tile *skillTile, extra ...any) error {
	var system bool
	columns := []any{&tile.ID, &tile.Slug, &tile.Name, &tile.Summary, &tile.Department, &tile.Publisher,
		&tile.VersionID, &tile.Version, &tile.Manifest, &system, &tile.created}
	if err := row.Scan(append(columns, extra...)...); err != nil {
		return err
	}
	tile.CreatedAt = at(tile.created)
	tile.Tags = []string{}
	tile.RiskFindings = []SkillRiskFinding{}
	if tile.Slug == protocol.DocumentDigestSkillSlug {
		var manifest struct {
			Smoke *string `json:"smoke_test_id"`
		}
		if err := json.Unmarshal(tile.Manifest, &manifest); err != nil {
			return err
		}
		tile.DocumentSample = documentSmokeApproved(tile.Slug, tile.Version, manifest.Smoke, system)
	}
	return nil
}

type skillDirectoryFilter struct {
	Slug                                                                        string
	Tenant, Member, Role, MemberDepartment, Device, Query, Department, Category string
	Sort, RiskLevel                                                             string
	Tags                                                                        []string
	HasScripts                                                                  *int
	Options, Tiles                                                              bool
}

type skillDirectoryCursor struct {
	Default   int
	Installs  int
	Published int64
	ID        string
}

func parseSkillDirectoryFilter(q url.Values, i Identity) (skillDirectoryFilter, error) {
	f := skillDirectoryFilter{Tenant: i.Tenant, Member: i.Member, Role: i.Role, MemberDepartment: i.Department,
		Slug:  strings.TrimSpace(q.Get("slug")),
		Query: strings.TrimSpace(q.Get("q")), Department: strings.TrimSpace(firstNonEmptyString(q.Get("department_id"), q.Get("department"))),
		Category: strings.TrimSpace(q.Get("category")), Sort: strings.TrimSpace(q.Get("sort")), RiskLevel: strings.TrimSpace(q.Get("risk_level"))}
	if f.Slug != "" && (len(f.Slug) > 64 || !catalogSlug.MatchString(f.Slug)) {
		return f, invalid
	}
	if f.Query != "" && !validSkillText(f.Query, 200) || f.Department != "" && !validUUID(f.Department) || f.Category != "" && !validSkillText(f.Category, 80) {
		return f, invalid
	}
	switch f.Sort {
	case "":
		f.Sort = "latest"
	case "latest", "popular", "default":
	default:
		return f, invalid
	}
	switch f.RiskLevel {
	case "", "low", "medium", "high":
	default:
		return f, invalid
	}
	switch q.Get("has_scripts") {
	case "":
	case "true", "1":
		f.HasScripts = new(1)
	case "false", "0":
		f.HasScripts = new(0)
	default:
		return f, invalid
	}
	for _, key := range []string{"tags", "tag"} {
		for _, raw := range q[key] {
			if raw == "" {
				continue
			}
			for tag := range strings.SplitSeq(raw, ",") {
				tag = strings.TrimSpace(tag)
				if !validSkillText(tag, 40) || len(f.Tags) >= 10 {
					return f, invalid
				}
				f.Tags = append(f.Tags, tag)
			}
		}
	}
	return f, nil
}

func (s *Server) skills(w http.ResponseWriter, r *http.Request, i Identity) error {
	return s.searchSkillList(w, r, i, false, r.Header.Get("Accept") == skillDirectoryMedia)
}

func (s *Server) searchSkillList(w http.ResponseWriter, r *http.Request, i Identity, options, tiles bool) error {
	ctx := r.Context()
	q := r.URL.Query()
	filter, err := parseSkillDirectoryFilter(q, i)
	if err != nil {
		return err
	}
	filter.Options, filter.Tiles, filter.Device = options, tiles, q.Get("device_id")
	if filter.Device != "" {
		if !validUUID(filter.Device) {
			return invalid
		}
		var device string
		if err := s.readDB().QueryRowContext(ctx, "SELECT id FROM devices WHERE tenant=$1 AND member=$2 AND id=$3 AND ($4='' OR id=$4)",
			i.Tenant, i.Member, filter.Device, i.Device).Scan(&device); err != nil {
			return err
		}
	}
	if i.Device != "" {
		filter.Device = i.Device
	}
	limit := 20
	if raw := q.Get("limit"); raw != "" {
		limit, err = strconv.Atoi(raw)
		if err != nil || limit < 1 || limit > 100 {
			return invalid
		}
	}
	var cursor skillDirectoryCursor
	if val := q.Get("cursor"); val != "" {
		if err := s.readPageCursor("skill-directory", filter, val, &cursor); err != nil || !validUUID(cursor.ID) || cursor.Published < 0 {
			return invalid
		}
	}
	page, err := s.skillDirectoryPage(ctx, filter, cursor, limit+1, 0)
	if err == nil && tiles {
		err = s.enrichSkillDirectoryPage(ctx, i, page)
	}
	if err != nil {
		return err
	}
	items := make([]any, 0, min(limit, len(page)))
	var next any
	for idx, entry := range page {
		if idx == limit {
			next = s.pageCursor("skill-directory", filter, page[idx-1].cursor)
			break
		}
		if tiles {
			items = append(items, entry.tile)
		} else {
			items = append(items, entry.catalog)
		}
	}
	w.Header().Add("Vary", "Accept")
	respond(w, 200, map[string]any{"items": items, "next_cursor": next, "has_more": next != nil})
	return nil
}

type skillDirectoryEntry struct {
	tile    skillTile
	catalog catalogSkill
	cursor  skillDirectoryCursor
	extra   skillEnrichment
}

// Missing metadata must be populated before a SQL risk filter and pagination,
// otherwise a legacy script would disappear from the result or be labelled low.
func (s *Server) cachePublishedSkillRisks(ctx context.Context, where string, args []any) error {
	rows, err := s.readDB().QueryContext(ctx, "SELECT v.id"+skillTileJoins+
		" LEFT JOIN skill_pipeline_meta pm ON pm.skill_version=v.id"+where+" AND pm.skill_version IS NULL", args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		if _, err := s.hydrateSkillPipelineMeta(ctx, id); err != nil {
			return err
		}
	}
	return nil
}

// The portal and direct client use the same visibility, search and ordering.
// The cursor compares the exact tuple used in ORDER BY, including the tie-breaker.
func (s *Server) skillDirectoryPage(ctx context.Context, f skillDirectoryFilter, cursor skillDirectoryCursor, limit, offset int) ([]skillDirectoryEntry, error) {
	if err := s.ensureSkillPipelineSchema(ctx); err != nil {
		return nil, err
	}
	args := []any{f.Tenant, f.MemberDepartment}
	bind := func(value any) string {
		args = append(args, value)
		return "$" + strconv.Itoa(len(args))
	}
	where := ` WHERE s.tenant=$1 AND s.archived=0 AND v.state='published' AND (` + visibleDepartment(2) + " OR " + bind(f.Options) + ")"
	if f.Options {
		where += " AND LENGTH(v.signature)>0"
	} else {
		where += ` AND v.id=(SELECT newest.id FROM skill_versions newest WHERE newest.skill=s.id
			AND newest.state='published' ORDER BY newest.created DESC,newest.rowid DESC LIMIT 1)`
	}
	if f.Department != "" {
		dept := bind(f.Department)
		where += " AND (s.department=" + dept + " OR EXISTS(SELECT 1 FROM skill_department_grants g WHERE g.skill=s.id AND g.department=" + dept + "))"
	}
	if f.Slug != "" {
		where += " AND s.slug=" + bind(f.Slug)
	}
	if f.Query != "" {
		where += " AND LOWER(s.name||' '||s.summary||' '||s.slug||' '||m.name||' '||s.tags) LIKE LOWER(" + bind("%"+deviceSearchEscape.Replace(f.Query)+"%") + ") ESCAPE '!'"
	}
	if f.Category != "" {
		where += " AND LOWER(s.category)=LOWER(" + bind(f.Category) + ")"
	}
	for _, tag := range f.Tags {
		where += " AND LOWER(s.tags) LIKE LOWER(" + bind("%"+deviceSearchEscape.Replace(j(tag))+"%") + ") ESCAPE '!'"
	}
	joins := skillTileJoins
	if f.RiskLevel != "" || f.HasScripts != nil {
		if err := s.cachePublishedSkillRisks(ctx, where, args); err != nil {
			return nil, err
		}
		joins += " JOIN skill_pipeline_meta pm ON pm.skill_version=v.id"
		if f.RiskLevel != "" {
			where += " AND pm.risk_level=" + bind(f.RiskLevel)
		}
		if f.HasScripts != nil {
			where += " AND pm.has_scripts=" + bind(*f.HasScripts)
		}
	}

	fields := skillTileColumns
	var keys, values []string
	addKey := func(column string, value any) {
		keys = append(keys, column)
		if cursor.ID != "" {
			values = append(values, bind(value))
		}
	}
	if f.Sort == "default" {
		fields += "," + skillDefaultRank
		addKey(skillDefaultRank, cursor.Default)
	}
	if f.Sort != "latest" {
		fields += "," + skillInstallCount
		addKey(skillInstallCount, cursor.Installs)
	}
	addKey(skillPublishedAt, cursor.Published)
	addKey("v.id", cursor.ID)
	if cursor.ID != "" {
		where += " AND (" + strings.Join(keys, ",") + ") < (" + strings.Join(values, ",") + ")"
	}
	if f.Tiles {
		fields += "," + skillDefaultRank + `,EXISTS(SELECT 1 FROM member_skill_installs mi
			WHERE mi.tenant=s.tenant AND mi.member=` + bind(f.Member) + ` AND mi.skill=s.id AND mi.installed=1)`
	} else {
		aggregate := "GROUP_CONCAT(g.department,',')"
		if s.dialect == database.PostgreSQL {
			aggregate = "string_agg(g.department,',')"
		}
		fields += `,s.category,s.tags,s.author,s.record_version,s.updated_at,
			COALESCE((SELECT ` + aggregate + ` FROM skill_department_grants g WHERE g.skill=s.id),'')`
	}
	query := "SELECT " + fields + joins + where + " ORDER BY " + strings.Join(keys, " DESC,") + " DESC LIMIT " + bind(limit) + " OFFSET " + bind(offset)
	rows, err := s.readDB().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	page := make([]skillDirectoryEntry, 0, limit)
	for rows.Next() {
		var entry skillDirectoryEntry
		var rank []any
		if f.Sort == "default" {
			rank = append(rank, &entry.cursor.Default)
		}
		if f.Sort != "latest" {
			rank = append(rank, &entry.cursor.Installs)
		}
		if f.Tiles {
			rank = append(rank, &entry.tile.IsDefault, &entry.tile.InstalledByMe)
			err = scanSkillTile(rows, &entry.tile, rank...)
		} else {
			entry.catalog, err = readCatalogTile(rows, &entry.tile, rank...)
		}
		if err != nil {
			return nil, err
		}
		entry.cursor.Published, entry.cursor.ID = entry.tile.created, entry.tile.VersionID
		page = append(page, entry)
	}
	return page, rows.Err()
}

func (s *Server) enrichSkillDirectoryPage(ctx context.Context, i Identity, page []skillDirectoryEntry) error {
	ids := make([]string, len(page))
	for idx := range page {
		ids[idx] = page[idx].tile.VersionID
	}
	enriched, err := s.loadSkillEnrichment(ctx, i, ids)
	if err != nil {
		return err
	}
	for idx, id := range ids {
		e := enriched[id]
		page[idx].extra = e
		t := &page[idx].tile
		t.Category, t.Tags = e.Category, e.Tags
		t.SkillRiskReport, t.skillProvenance = e.SkillRiskReport, e.skillProvenance
		t.AuthorName, t.Scenario, t.StepsPreview = e.AuthorName, e.Scenario, e.StepsPreview
		t.InstallCount = e.InstallCount
		t.RequiredConnectors, t.HasOpenAIYAML, t.TargetClients = e.RequiredConnectors, e.HasOpenAIYAML, e.TargetClients
		t.Ed25519Sig = e.Ed25519Sig
	}
	return nil
}

func readCatalogTile(row interface{ Scan(...any) error }, tile *skillTile, rank ...any) (catalogSkill, error) {
	var c catalogSkill
	var tags, departments string
	var updated int64
	err := scanSkillTile(row, tile, append(rank, &c.Category, &tags, &c.Author, &c.Version, &updated, &departments)...)
	if err != nil {
		return c, err
	}
	if err = json.Unmarshal([]byte(tags), &c.Tags); err != nil {
		return c, err
	}
	c.ID, c.Slug, c.Name, c.Summary = tile.ID, tile.Slug, tile.Name, tile.Summary
	c.Published, c.Updated = &tile.VersionID, at(updated)
	c.Visibility.Scope = "tenant"
	if tile.Department != "" {
		c.Visibility.Scope = "departments"
		c.Visibility.Departments = []string{tile.Department}
		if departments != "" {
			c.Visibility.Departments = strings.Split(departments, ",")
			slices.Sort(c.Visibility.Departments)
		}
	}
	return c, nil
}
