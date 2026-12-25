package management

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

const modelGrantSchema = `
CREATE TABLE model_grant_sets(
	tenant TEXT NOT NULL REFERENCES tenants(id), subject TEXT NOT NULL, version INTEGER NOT NULL DEFAULT 1,
	model_ids TEXT, PRIMARY KEY(tenant,subject)
);
`

const platformModelSubject = "platform"
const tenantModelSubject = "tenant"

var errModelDenied = errors.New("MODEL_NOT_ALLOWED")
var modelGrantConflict = fault{409, "VERSION_CONFLICT", "模型授权已变化，请刷新后重试"}

type modelGrantView struct {
	Allowed   []string `json:"allowed_model_ids"`
	Effective []string `json:"effective_model_ids"`
	Version   int64    `json:"version"`
}

type modelScope struct {
	IDs     []string
	Version int64
}

func decodeModelScope(s sql.NullString, inherited []string) ([]string, error) {
	if !s.Valid {
		return inherited, nil
	}
	var ids []string
	if err := json.Unmarshal([]byte(s.String), &ids); err != nil {
		return nil, err
	}
	return ids, nil
}

type modelAccess struct {
	Platform, Tenant, Department, Member modelScope
	TenantPolicyDisabled                 bool
}

func departmentGrantSubject(deptID string) string {
	return "dept:" + deptID
}

func (s *Server) modelAccess(ctx context.Context, db queryer, tenant, member string) (modelAccess, error) {
	var grants modelAccess
	var platform, org, deptGrant, user sql.NullString
	var tenantAllowed, memberAllowed bool
	deptSubject := ""
	memberSubject := member
	if strings.HasPrefix(member, "dept:") {
		deptSubject = member
		memberSubject = ""
	}
	err := db.QueryRowContext(ctx, `SELECT p.model_ids,t.model_ids,d.model_ids,m.model_ids,
		COALESCE(p.version,1),COALESCE(t.version,1),COALESCE(d.version,1),COALESCE(m.version,1),
		COALESCE((SELECT allowed FROM model_policies WHERE tenant=x.id AND subject='tenant'),1),
		COALESCE((SELECT allowed FROM model_policies WHERE tenant=x.id AND subject=$2),1)
		FROM tenants x
		LEFT JOIN model_grant_sets p ON p.tenant=x.id AND p.subject='platform'
		LEFT JOIN model_grant_sets t ON t.tenant=x.id AND t.subject='tenant'
		LEFT JOIN model_grant_sets d ON d.tenant=x.id AND d.subject=CASE
			WHEN $3<>'' THEN $3
			ELSE 'dept:' || COALESCE((SELECT department FROM members WHERE tenant=x.id AND id=$2 AND department<>''),'__none__')
		END
		LEFT JOIN model_grant_sets m ON m.tenant=x.id AND m.subject=$2
		WHERE x.id=$1`, tenant, memberSubject, deptSubject).Scan(
		&platform, &org, &deptGrant, &user,
		&grants.Platform.Version, &grants.Tenant.Version, &grants.Department.Version, &grants.Member.Version,
		&tenantAllowed, &memberAllowed)
	if err != nil {
		return grants, err
	}
	primary := []string{}
	if _, configured := s.modelRoute(s.Config.Model); configured {
		primary = append(primary, makeModelID(s.Config.Model))
	}
	channels, err := s.queryChannelCandidates(ctx, db, tenant, "")
	if err != nil {
		return grants, err
	}
	dynIDs := make([]string, 0, len(channels))
	autoGrant := make(map[string]bool)
	for _, c := range channels {
		id := makeModelID(c.Route.Name)
		if _, seen := autoGrant[id]; !seen {
			dynIDs = append(dynIDs, id)
		}
		autoGrant[id] = autoGrant[id] || c.AutoGrant
	}
	defaultPlatform := append(slices.Clone(primary), dynIDs...)
	if grants.Platform.IDs, err = decodeModelScope(platform, defaultPlatform); err != nil {
		return grants, err
	}
	for _, id := range dynIDs {
		if !slices.Contains(grants.Platform.IDs, id) {
			grants.Platform.IDs = append(grants.Platform.IDs, id)
		}
	}
	grants.TenantPolicyDisabled = !tenantAllowed
	tenantDefault := slices.Clone(primary)
	for _, id := range dynIDs {
		if autoGrant[id] {
			tenantDefault = append(tenantDefault, id)
		}
	}
	if !tenantAllowed {
		tenantDefault = []string{}
	}
	if grants.Tenant.IDs, err = decodeModelScope(org, tenantDefault); err != nil {
		return grants, err
	}
	if grants.Department.IDs, err = decodeModelScope(deptGrant, grants.Tenant.IDs); err != nil {
		return grants, err
	}
	memberDefault := grants.Department.IDs
	if !memberAllowed {
		memberDefault = []string{}
	}
	if grants.Member.IDs, err = decodeModelScope(user, memberDefault); err != nil {
		return grants, err
	}
	return grants, nil
}

func (a modelAccess) permits(id string, subject string) bool {
	if !slices.Contains(a.Platform.IDs, id) {
		return false
	}
	if subject == platformModelSubject {
		return true
	}
	if a.TenantPolicyDisabled {
		return false
	}
	if subject == tenantModelSubject {
		return slices.Contains(a.Tenant.IDs, id)
	}
	if strings.HasPrefix(subject, "dept:") {
		return slices.Contains(a.Department.IDs, id)
	}
	return slices.Contains(a.Member.IDs, id)
}

func (s *Server) modelGranted(ctx context.Context, db queryer, i Identity, model string) error {
	if !i.permitsKeyModel(model) {
		return errModelDenied
	}
	grants, err := s.modelAccess(ctx, db, i.Tenant, i.Member)
	if err != nil {
		return err
	}
	if !grants.permits(makeModelID(model), i.Member) {
		return errModelDenied
	}
	return nil
}

type catalogModel struct {
	ID            string      `json:"id"`
	Name          string      `json:"public_name"`
	Display       string      `json:"display_name"`
	Capability    string      `json:"capability_profile_id"`
	Certification string      `json:"certification_state"`
	Price         priceRecord `json:"current_price"`
	OutputLimit   int64       `json:"max_output_tokens"`
	Enabled       bool        `json:"enabled"`
}

func modelPaused(ctx context.Context, db queryer, tenant, name string) (bool, error) {
	var paused bool
	err := db.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM route_pauses WHERE (tenant=$1 OR tenant='') AND route=$2)", tenant, name).Scan(&paused)
	return paused, err
}

func (s *Server) modelView(ctx context.Context, tenant string, route modelRoute, now time.Time, enabled bool) (catalogModel, error) {
	model := catalogModel{ID: makeModelID(route.Name), Name: route.Name, Display: route.Display,
		Capability: uuid.NewSHA1(uuid.NameSpaceOID, []byte("YUE/responses/text/"+route.Name)).String(),
		Enabled:    enabled, OutputLimit: route.OutputLimit, Certification: "certified"}
	var err error
	model.Price, err = activePriceRecord(ctx, s.DB, route, now)
	if err != nil {
		return model, err
	}
	paused, err := modelPaused(ctx, s.DB, tenant, route.Name)
	if paused {
		model.Certification, model.Enabled = "paused", false
	}
	return model, err
}

func (s *Server) modelCatalog(w http.ResponseWriter, r *http.Request, i Identity) error {
	return s.listModels(w, r, i, "")
}

func (s *Server) tenantModelCatalog(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	return s.listModels(w, r, i, tenantModelSubject)
}

func (s *Server) platformModelCatalog(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.TenantOperator() && i.Role != "pricing" {
		return denied
	}
	return s.listModels(w, r, i, platformModelSubject)
}

func (s *Server) listModels(w http.ResponseWriter, r *http.Request, i Identity, view string) error {
	ctx := r.Context()
	grants, err := s.modelAccess(ctx, s.DB, i.Tenant, i.Member)
	if err != nil {
		return err
	}
	count := 20
	if raw := r.URL.Query().Get("limit"); raw != "" {
		if count, err = strconv.Atoi(raw); err != nil || count < 1 || count > maxModelRoutes {
			return invalid
		}
	}
	filter := []string{i.Tenant, i.Member, i.Role, i.Device, view}
	var after string
	if cursor := r.URL.Query().Get("cursor"); cursor != "" {
		if err := s.readPageCursor("model-catalog", filter, cursor, &after); err != nil || !modelNamePattern.MatchString(after) {
			return invalid
		}
	}
	now := time.Now()
	items := make([]catalogModel, 0, count)
	var next any
	allModels, err := s.registeredModelsForTenant(ctx, s.DB, i.Tenant)
	if err != nil {
		return err
	}
	tenant := i.Tenant
	if view == platformModelSubject {
		tenant = ""
		allModels = s.registeredModels()
	}
	for _, route := range allModels {
		id := makeModelID(route.Name)
		if route.Name <= after || (view == tenantModelSubject && !slices.Contains(grants.Platform.IDs, id)) ||
			(view == "" && !grants.permits(id, i.Member)) {
			continue
		}
		if len(items) == count {
			next = s.pageCursor("model-catalog", filter, items[len(items)-1].Name)
			break
		}
		model, err := s.modelView(ctx, tenant, route, now, view == platformModelSubject || grants.permits(id, tenantModelSubject))
		if err != nil {
			return err
		}
		items = append(items, model)
	}
	respond(w, 200, map[string]any{"items": items, "next_cursor": next, "has_more": next != nil})
	return nil
}

func modelGrantScope(ctx context.Context, db queryer, i Identity, r *http.Request) (tenant, subject, kind, target string, err error) {
	id := r.PathValue("id")
	tenant = i.Tenant
	if platform := r.PathValue("tenant"); platform != "" {
		if !i.TenantOperator() {
			err = denied
		} else if !validUUID(platform) {
			err = notFound
		}
		return platform, platformModelSubject, "tenant", platform, err
	}
	if !i.Admin() {
		return "", "", "", "", denied
	}
	if id == "" {
		return tenant, tenantModelSubject, "tenant", tenant, nil
	}
	var member string
	err = db.QueryRowContext(ctx, "SELECT id FROM members WHERE id=$1 AND tenant=$2 AND role IN ('member','admin','dept_admin','reviewer','ops')",
		id, tenant).Scan(&member)
	return tenant, id, "member", id, err
}

func (s *Server) readModelGrant(ctx context.Context, db queryer, tenant, subject string) (modelGrantView, error) {
	member := subject
	if subject == tenantModelSubject || subject == platformModelSubject {
		member = ""
	}
	access, err := s.modelAccess(ctx, db, tenant, member)
	if err != nil {
		return modelGrantView{}, err
	}
	scope := access.Member
	if strings.HasPrefix(subject, "dept:") {
		scope = access.Department
	}
	if subject == tenantModelSubject {
		scope = access.Tenant
	}
	if subject == platformModelSubject {
		scope = access.Platform
	}
	out := modelGrantView{Version: scope.Version, Allowed: []string{}, Effective: []string{}}
	registered, err := s.registeredModelsForTenant(ctx, db, tenant)
	if err != nil {
		return modelGrantView{}, err
	}
	for _, route := range registered {
		id := makeModelID(route.Name)
		if slices.Contains(scope.IDs, id) {
			out.Allowed = append(out.Allowed, id)
		}
		if access.permits(id, subject) {
			paused, err := modelPaused(ctx, db, tenant, route.Name)
			if err != nil {
				return out, err
			}
			if !paused {
				out.Effective = append(out.Effective, id)
			}
		}
	}
	slices.Sort(out.Allowed)
	slices.Sort(out.Effective)
	return out, nil
}

func (s *Server) modelGrant(w http.ResponseWriter, r *http.Request, i Identity) error {
	tenant, subject, _, _, err := modelGrantScope(r.Context(), s.DB, i, r)
	if err != nil {
		return err
	}
	view, err := s.readModelGrant(r.Context(), s.DB, tenant, subject)
	if err != nil {
		return err
	}
	respondMutation(w, 200, j(view))
	return nil
}

func (s *Server) updateModelGrant(w http.ResponseWriter, r *http.Request, i Identity) error {
	ctx := r.Context()
	tenant, subject, kind, target, err := modelGrantScope(ctx, s.DB, i, r)
	if err != nil {
		return err
	}
	var input struct {
		IDs     []string `json:"allowed_model_ids"`
		Models  []string `json:"models"`
		Allowed *bool    `json:"allowed"`
		Reason  string   `json:"reason"`
	}
	if err = decode(w, r, &input); err != nil {
		return err
	}
	if input.IDs == nil && input.Models != nil {
		input.IDs = input.Models
	}
	reason := strings.TrimSpace(input.Reason)
	if !bounded(reason, 2000) {
		return invalid
	}
	if input.Allowed != nil && input.IDs == nil && subject != platformModelSubject {
		return s.updateLegacyGrant(w, r, i, subject, kind, target, *input.Allowed, input.Reason)
	}
	if input.Allowed != nil || input.IDs == nil || len(input.IDs) > maxModelRoutes {
		return invalid
	}
	hasIfMatch := r.Header.Get("If-Match") != ""
	var version int64
	if hasIfMatch || !s.Config.SelfHosted {
		version, err = matchVersion(r)
		if err != nil {
			return err
		}
	}
	if s.Config.SelfHosted {
		for idx, raw := range input.IDs {
			raw = strings.TrimSpace(raw)
			if raw != "" && !validUUID(raw) {
				input.IDs[idx] = makeModelID(raw)
			}
		}
	}
	slices.Sort(input.IDs)
	if len(slices.Compact(slices.Clone(input.IDs))) != len(input.IDs) {
		return invalid
	}
	return s.mutateForTenant(w, r, i, []any{input.IDs, reason, version}, 200, tenant, func(tx *sql.Tx) (any, error) {
		if _, _, _, _, err := modelGrantScope(ctx, tx, i, r); err != nil {
			return nil, err
		}
		before, err := s.readModelGrant(ctx, tx, tenant, subject)
		if err != nil {
			return nil, err
		}
		if (hasIfMatch || !s.Config.SelfHosted) && before.Version != version {
			return nil, modelGrantConflict
		}
		version = before.Version
		grants, err := s.modelAccess(ctx, tx, tenant, "")
		if err != nil {
			return nil, err
		}
		registered, err := s.registeredModelsForTenant(ctx, tx, tenant)
		if err != nil {
			return nil, err
		}
		knownIDs := make(map[string]bool, len(registered))
		for _, r := range registered {
			knownIDs[makeModelID(r.Name)] = true
		}
		for _, id := range input.IDs {
			if !knownIDs[id] {
				return nil, notFound
			}
			if subject != platformModelSubject && !slices.Contains(grants.Platform.IDs, id) && !slices.Contains(before.Allowed, id) {
				return nil, fault{422, "MODEL_NOT_PLATFORM_GRANTED", "所选模型没有平台授权"}
			}
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO model_grant_sets(tenant,subject,version,model_ids) VALUES($1,$2,$3,$4)
			ON CONFLICT(tenant,subject) DO UPDATE SET version=excluded.version,model_ids=excluded.model_ids`,
			tenant, subject, version+1, j(input.IDs)); err != nil {
			return nil, err
		}
		action := "model.grant"
		if subject == platformModelSubject {
			action = "model.platform_grant"
		}
		auditor := i
		auditor.Tenant = tenant
		if err = auditMutation(tx, w, auditor, action, kind, target, reason,
			auditField("allowed_model_ids", strings.Join(before.Allowed, ", "), strings.Join(input.IDs, ", "))); err != nil {
			return nil, err
		}
		return s.readModelGrant(ctx, tx, tenant, subject)
	})
}

func (s *Server) updateLegacyGrant(w http.ResponseWriter, r *http.Request, i Identity, subject, kind, target string, allowed bool, reason string) error {
	// Keep the prior request digest for in-flight retries. Legacy toggles
	// restore inheritance from the applicable parent scope.
	input := struct {
		Allowed *bool  `json:"allowed"`
		Reason  string `json:"reason"`
	}{&allowed, reason}
	return s.mutate(w, r, i, input, func(tx *sql.Tx) (any, error) {
		old, err := s.readModelGrant(r.Context(), tx, i.Tenant, subject)
		if err != nil {
			return nil, err
		}
		var before bool
		if err = tx.QueryRow("SELECT COALESCE((SELECT allowed FROM model_policies WHERE tenant=$1 AND subject=$2),1)", i.Tenant, subject).Scan(&before); err != nil {
			return nil, err
		}
		if _, err = tx.Exec("INSERT INTO model_policies VALUES($1,$2,CASE WHEN $3 THEN 1 ELSE 0 END) ON CONFLICT(tenant,subject) DO UPDATE SET allowed=excluded.allowed",
			i.Tenant, subject, allowed); err != nil {
			return nil, err
		}
		_, err = tx.Exec(`INSERT INTO model_grant_sets(tenant,subject,version,model_ids) VALUES($1,$2,$3,NULL)
			ON CONFLICT(tenant,subject) DO UPDATE SET version=excluded.version,model_ids=NULL`, i.Tenant, subject, old.Version+1)
		if err != nil {
			return nil, err
		}
		return map[string]bool{"allowed": allowed}, auditMutation(tx, w, i, "model.grant", kind, target, reason, auditBool("allowed", before, allowed))
	})
}

func (s *Server) departmentGrantResponse(ctx context.Context, db queryer, tenant string, view modelGrantView) map[string]any {
	nameByID := map[string]string{}
	if registered, err := s.registeredModelsForTenant(ctx, db, tenant); err == nil {
		for _, r := range registered {
			nameByID[makeModelID(r.Name)] = r.Name
		}
	}
	models := make([]string, 0, len(view.Allowed))
	for _, id := range view.Allowed {
		if name := nameByID[id]; name != "" {
			models = append(models, name)
		} else {
			models = append(models, id)
		}
	}
	effectiveModels := make([]string, 0, len(view.Effective))
	for _, id := range view.Effective {
		if name := nameByID[id]; name != "" {
			effectiveModels = append(effectiveModels, name)
		} else {
			effectiveModels = append(effectiveModels, id)
		}
	}
	return map[string]any{
		"allowed_model_ids":   view.Allowed,
		"effective_model_ids": view.Effective,
		"models":              models,
		"effective_models":    effectiveModels,
		"version":             view.Version,
	}
}

func (s *Server) departmentModelGrant(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	deptID := r.PathValue("id")
	if !validUUID(deptID) {
		return notFound
	}
	var exists string
	if err := s.DB.QueryRowContext(r.Context(), "SELECT id FROM departments WHERE id=$1 AND tenant=$2", deptID, i.Tenant).Scan(&exists); err != nil {
		return err
	}
	view, err := s.readModelGrant(r.Context(), s.DB, i.Tenant, departmentGrantSubject(deptID))
	if err != nil {
		return err
	}
	respondMutation(w, http.StatusOK, j(s.departmentGrantResponse(r.Context(), s.DB, i.Tenant, view)))
	return nil
}

func (s *Server) updateDepartmentModelGrant(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	ctx := r.Context()
	deptID := r.PathValue("id")
	if !validUUID(deptID) {
		return notFound
	}
	var input struct {
		IDs     []string `json:"allowed_model_ids"`
		Models  []string `json:"models"`
		Inherit bool     `json:"inherit_tenant"`
		Reason  string   `json:"reason"`
	}
	if err := decode(w, r, &input); err != nil {
		return err
	}
	if input.IDs == nil && input.Models != nil {
		input.IDs = input.Models
	}
	reason := strings.TrimSpace(input.Reason)
	if reason == "" {
		reason = "设置部门模型白名单"
	}
	if !bounded(reason, 2000) || (!input.Inherit && (input.IDs == nil || len(input.IDs) > maxModelRoutes)) {
		return invalid
	}
	var version int64
	hasIfMatch := r.Header.Get("If-Match") != ""
	if hasIfMatch {
		var err error
		version, err = matchVersion(r)
		if err != nil {
			return err
		}
	}
	subject := departmentGrantSubject(deptID)
	normalized := make([]string, 0, len(input.IDs))
	if !input.Inherit {
		for _, raw := range input.IDs {
			raw = strings.TrimSpace(raw)
			if raw == "" {
				continue
			}
			if !validUUID(raw) {
				raw = makeModelID(raw)
			}
			if !slices.Contains(normalized, raw) {
				normalized = append(normalized, raw)
			}
		}
		slices.Sort(normalized)
	}

	return s.mutateOptionalIdem(w, r, i, []any{deptID, normalized, input.Inherit, reason, version}, http.StatusOK, func(tx *sql.Tx) (any, error) {
		var deptName string
		if err := tx.QueryRowContext(ctx, "SELECT name FROM departments WHERE id=$1 AND tenant=$2", deptID, i.Tenant).Scan(&deptName); err != nil {
			return nil, err
		}
		before, err := s.readModelGrant(ctx, tx, i.Tenant, subject)
		if err != nil {
			return nil, err
		}
		if hasIfMatch && before.Version != version {
			return nil, modelGrantConflict
		}
		if input.Inherit {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO model_grant_sets(tenant, subject, version, model_ids) VALUES($1, $2, $3, NULL)
				ON CONFLICT(tenant, subject) DO UPDATE SET version=excluded.version, model_ids=NULL`,
				i.Tenant, subject, before.Version+1); err != nil {
				return nil, err
			}
		} else {
			grants, err := s.modelAccess(ctx, tx, i.Tenant, "")
			if err != nil {
				return nil, err
			}
			registered, err := s.registeredModelsForTenant(ctx, tx, i.Tenant)
			if err != nil {
				return nil, err
			}
			knownIDs := make(map[string]bool, len(registered))
			for _, route := range registered {
				knownIDs[makeModelID(route.Name)] = true
			}
			for _, id := range normalized {
				if !knownIDs[id] {
					return nil, notFound
				}
				if !slices.Contains(grants.Platform.IDs, id) && !slices.Contains(before.Allowed, id) {
					return nil, fault{422, "MODEL_NOT_PLATFORM_GRANTED", "所选模型没有平台授权"}
				}
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO model_grant_sets(tenant, subject, version, model_ids) VALUES($1, $2, $3, $4)
				ON CONFLICT(tenant, subject) DO UPDATE SET version=excluded.version, model_ids=excluded.model_ids`,
				i.Tenant, subject, before.Version+1, j(normalized)); err != nil {
				return nil, err
			}
		}
		if err := auditMutation(tx, w, i, "model.department_grant", "department", deptID, reason,
			auditField("allowed_model_ids", strings.Join(before.Allowed, ", "), strings.Join(normalized, ", "))); err != nil {
			return nil, err
		}
		updated, err := s.readModelGrant(ctx, tx, i.Tenant, subject)
		if err != nil {
			return nil, err
		}
		return s.departmentGrantResponse(ctx, tx, i.Tenant, updated), nil
	})
}

func extractGatewayModelsToken(r *http.Request) string {
	if auth := strings.TrimSpace(r.Header.Get("Authorization")); auth != "" {
		typ, tok, ok := strings.Cut(auth, " ")
		tok = strings.TrimSpace(tok)
		if ok && strings.EqualFold(typ, "Bearer") && len(tok) >= 20 && len(tok) <= 160 {
			return tok
		}
	}
	if apiKey := strings.TrimSpace(r.Header.Get("x-api-key")); len(apiKey) >= 20 && len(apiKey) <= 160 {
		return apiKey
	}
	return ""
}

func (s *Server) gatewayModels(w http.ResponseWriter, r *http.Request) {
	ctx, token := r.Context(), extractGatewayModelsToken(r)
	if token == "" {
		gatewayError(w, 401, "INVALID_MODEL_CREDENTIAL", "模型凭证无效", "", "")
		return
	}
	i, err := authDevice(ctx, s.DB, "model", token)
	if errors.Is(err, sql.ErrNoRows) {
		gatewayError(w, 401, "INVALID_MODEL_CREDENTIAL", "模型凭证已失效", "", "")
		return
	}
	if err != nil {
		gatewayError(w, 503, "AUTH_UNAVAILABLE", "暂时无法验证模型准入", "", "")
		return
	}
	if i.TenantStatus != "active" {
		reason := tenantUnavailable(i.TenantStatus)
		gatewayError(w, reason.status, reason.code, reason.message, "", "")
		return
	}
	grants, err := s.readModelGrant(ctx, s.DB, i.Tenant, i.Member)
	if err != nil {
		gatewayError(w, 503, "AUTH_UNAVAILABLE", "暂时无法验证模型准入", "", "")
		return
	}
	items := make([]map[string]any, 0, len(grants.Effective))
	registered, err := s.registeredModelsForTenant(ctx, s.DB, i.Tenant)
	if err != nil {
		gatewayError(w, 503, "AUTH_UNAVAILABLE", "暂时无法读取模型目录", "", "")
		return
	}
	for _, route := range registered {
		if slices.Contains(grants.Effective, makeModelID(route.Name)) && i.permitsKeyModel(route.Name) {
			items = append(items, map[string]any{"id": route.Name, "object": "model", "created": 0, "owned_by": "yue-workbench"})
		}
	}
	respond(w, 200, map[string]any{"object": "list", "data": items})
}
