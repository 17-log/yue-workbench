package management

import (
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

type modelProviderView struct {
	ID                  string `json:"id"`
	Name                string `json:"name"`
	ProviderType        string `json:"provider_type"`
	BaseURL             string `json:"base_url"`
	HasAPIKey           bool   `json:"has_api_key"`
	APIKeyHint          string `json:"api_key_hint,omitempty"`
	AuthMode            string `json:"auth_mode"`
	HasCustomHeaders    bool   `json:"has_custom_headers"`
	ProxyURL            string `json:"proxy_url,omitempty"`
	TimeoutMS           int64  `json:"timeout_ms"`
	SourceKind          string `json:"source_kind"`
	SourceLabel         string `json:"source_label"`
	Enabled             bool   `json:"enabled"`
	ChannelCount        int    `json:"channel_count"`
	HealthyChannelCount int    `json:"healthy_channel_count"`
	CreatedAt           string `json:"created_at"`
	UpdatedAt           string `json:"updated_at"`
}

type modelProviderInput struct {
	Name               string            `json:"name"`
	ProviderType       string            `json:"provider_type"`
	Provider           string            `json:"provider"`
	BaseURL            string            `json:"base_url"`
	UpstreamURL        string            `json:"upstream_url"`
	APIKey             string            `json:"api_key"`
	ClearAPIKey        bool              `json:"clear_api_key"`
	AuthMode           string            `json:"auth_mode"`
	CustomHeaders      map[string]string `json:"custom_headers"`
	ClearCustomHeaders bool              `json:"clear_custom_headers"`
	ClearProxy         bool              `json:"clear_proxy"`
	ProxyURL           string            `json:"proxy_url"`
	TimeoutMS          *int64            `json:"timeout_ms"`
	SourceKind         string            `json:"source_kind"`
	Enabled            *bool             `json:"enabled"`
}

func normalizeAuthMode(raw, providerType string) (string, error) {
	v := strings.ToLower(strings.TrimSpace(raw))
	switch v {
	case "":
		switch strings.ToLower(strings.TrimSpace(providerType)) {
		case "anthropic", "claude":
			return "x-api-key", nil
		case "azure":
			return "api-key", nil
		default:
			return "bearer", nil
		}
	case "bearer", "authorization":
		return "bearer", nil
	case "x-api-key":
		return "x-api-key", nil
	case "api-key":
		return "api-key", nil
	case "none":
		return "none", nil
	default:
		return "", fault{400, "INVALID_AUTH_MODE", "认证头模式仅支持 bearer、x-api-key、api-key 或 none"}
	}
}

func (s *Server) validateProviderInput(in *modelProviderInput) error {
	in.Name = strings.TrimSpace(in.Name)
	in.ProviderType = strings.ToLower(strings.TrimSpace(in.ProviderType))
	if in.ProviderType == "" {
		in.ProviderType = strings.ToLower(strings.TrimSpace(in.Provider))
	}
	if in.ProviderType == "" {
		in.ProviderType = "openai_compatible"
	}
	if !providerSlugRegex.MatchString(in.ProviderType) {
		return fault{400, "INVALID_REQUEST", "不支持的模型供应方类型"}
	}
	if in.Name == "" {
		in.Name = providerDisplayLabel(in.ProviderType)
	}
	if !validSkillText(in.Name, 128) {
		return fault{400, "INVALID_REQUEST", "供应方名称无效"}
	}
	if strings.TrimSpace(in.BaseURL) == "" {
		in.BaseURL = strings.TrimSpace(in.UpstreamURL)
	}
	var err error
	in.BaseURL, err = s.validChannelURL(in.BaseURL)
	if err != nil {
		return err
	}
	in.AuthMode, err = normalizeAuthMode(in.AuthMode, in.ProviderType)
	if err != nil {
		return err
	}
	if len(in.APIKey) > 1024 {
		return fault{400, "INVALID_REQUEST", "API Key 长度超出限制"}
	}
	if err = validateCustomHeadersMap(in.CustomHeaders); err != nil {
		return err
	}
	in.ProxyURL, err = validateProxyURL(in.ProxyURL, s.Config.SelfHosted || s.Config.AllowLANHTTP)
	if err != nil {
		return err
	}
	if in.TimeoutMS != nil && (*in.TimeoutMS < 1000 || *in.TimeoutMS > 600000) {
		return fault{400, "INVALID_REQUEST", "超时时间须在 1000..600000 毫秒之间"}
	}
	in.SourceKind = inferSourceKind(in.ProviderType, in.BaseURL, in.SourceKind)
	return nil
}

func (s *Server) listModelProviders(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Ops() {
		return denied
	}
	if err := s.ensureChannelHAMigrated(r.Context()); err != nil {
		return err
	}
	nowUnix := time.Now().Unix()
	rows, err := s.DB.QueryContext(r.Context(), `
		SELECT p.id, p.name, p.provider_type, p.base_url, p.api_key_enc, p.api_key_hint,
		       p.auth_mode, p.custom_headers_enc, p.proxy_url, p.timeout_ms, p.source_kind, p.enabled,
		       p.created, p.updated,
		       (SELECT COUNT(*) FROM dynamic_model_channels c WHERE c.tenant=p.tenant AND c.provider_id=p.id),
		       (SELECT COUNT(*) FROM dynamic_model_channels c WHERE c.tenant=p.tenant AND c.provider_id=p.id AND c.enabled=1 AND c.drained=0 AND c.cooldown_until<=$2)
		FROM model_providers p
		WHERE p.tenant=$1
		ORDER BY p.created DESC, p.name ASC`, i.Tenant, nowUnix)
	if err != nil {
		return err
	}
	defer rows.Close()

	items := make([]modelProviderView, 0)
	for rows.Next() {
		var item modelProviderView
		var keyEnc, headersEnc string
		var enabledInt int
		var created, updated int64
		if err := rows.Scan(&item.ID, &item.Name, &item.ProviderType, &item.BaseURL, &keyEnc, &item.APIKeyHint,
			&item.AuthMode, &headersEnc, &item.ProxyURL, &item.TimeoutMS, &item.SourceKind, &enabledInt,
			&created, &updated, &item.ChannelCount, &item.HealthyChannelCount); err != nil {
			return err
		}
		item.ProxyURL = redactProxyURL(item.ProxyURL)
		item.HasAPIKey = keyEnc != ""
		item.HasCustomHeaders = headersEnc != ""
		item.Enabled = enabledInt != 0
		item.SourceKind = inferSourceKind(item.ProviderType, item.BaseURL, item.SourceKind)
		item.SourceLabel = sourceKindDisplayLabel(item.ProviderType, item.SourceKind)
		item.CreatedAt = at(created)
		item.UpdatedAt = at(updated)
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	respond(w, http.StatusOK, map[string]any{"items": items})
	return nil
}

func (s *Server) createModelProvider(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	if err := s.ensureChannelHAMigrated(r.Context()); err != nil {
		return err
	}
	var in modelProviderInput
	if err := decode(w, r, &in); err != nil {
		return err
	}
	if err := s.validateProviderInput(&in); err != nil {
		return err
	}
	keyPlain := strings.TrimSpace(in.APIKey)
	keyEnc, err := s.encryptChannelKey(keyPlain)
	if err != nil {
		return err
	}
	keyHint := maskAPIKey(keyPlain)
	headersEnc, err := s.encryptCustomHeaders(in.CustomHeaders)
	if err != nil {
		return err
	}
	timeoutMS := defaultChannelTimeoutMS
	if in.TimeoutMS != nil {
		timeoutMS = *in.TimeoutMS
	}
	enabled := 1
	if in.Enabled != nil && !*in.Enabled {
		enabled = 0
	}
	digestIn := in
	digestIn.APIKey = ""
	digestIn.CustomHeaders = nil
	return s.mutateOptionalIdem(w, r, i, digestIn, http.StatusCreated, func(tx *sql.Tx) (any, error) {
		id := uuid.NewString()
		now := time.Now().Unix()
		if _, err := tx.ExecContext(r.Context(), `
			INSERT INTO model_providers(
				id, tenant, name, provider_type, base_url, api_key_enc, api_key_hint,
				auth_mode, custom_headers_enc, proxy_url, timeout_ms, source_kind, enabled, created, updated
			) VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$14)`,
			id, i.Tenant, in.Name, in.ProviderType, in.BaseURL, keyEnc, keyHint,
			in.AuthMode, headersEnc, in.ProxyURL, timeoutMS, in.SourceKind, enabled, now); err != nil {
			return nil, err
		}
		if err := auditMutation(tx, w, i, "model_provider.create", "model_provider", id, in.Name,
			auditField("provider_type", "", in.ProviderType), auditField("base_url", "", in.BaseURL)); err != nil {
			return nil, err
		}
		return modelProviderView{
			ID: id, Name: in.Name, ProviderType: in.ProviderType, BaseURL: in.BaseURL,
			HasAPIKey: keyEnc != "", APIKeyHint: keyHint, AuthMode: in.AuthMode,
			HasCustomHeaders: headersEnc != "", ProxyURL: redactProxyURL(in.ProxyURL), TimeoutMS: timeoutMS,
			SourceKind: in.SourceKind, SourceLabel: sourceKindDisplayLabel(in.ProviderType, in.SourceKind),
			Enabled: enabled != 0, CreatedAt: at(now), UpdatedAt: at(now),
		}, nil
	})
}

func (s *Server) updateModelProvider(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Ops() {
		return denied
	}
	if err := s.ensureChannelHAMigrated(r.Context()); err != nil {
		return err
	}
	id := r.PathValue("id")
	if !validUUID(id) {
		return notFound
	}
	var in modelProviderInput
	if err := decodeOperationalPatch(w, r, i, &in, "enabled", "timeout_ms"); err != nil {
		return err
	}
	in.ClearProxy = in.ClearProxy || r.URL.Query().Get("clear_proxy") == "1"
	digestIn := in
	digestIn.APIKey = ""
	digestIn.CustomHeaders = nil
	return s.mutateOptionalIdem(w, r, i, digestIn, http.StatusOK, func(tx *sql.Tx) (any, error) {
		var cur modelProviderView
		var oldKeyEnc, oldHeadersEnc string
		var oldEnabled int
		var created int64
		err := tx.QueryRowContext(r.Context(), `
			SELECT name, provider_type, base_url, api_key_enc, api_key_hint, auth_mode, custom_headers_enc,
			       proxy_url, timeout_ms, source_kind, enabled, created
			FROM model_providers WHERE id=$1 AND tenant=$2`, id, i.Tenant).Scan(
			&cur.Name, &cur.ProviderType, &cur.BaseURL, &oldKeyEnc, &cur.APIKeyHint, &cur.AuthMode,
			&oldHeadersEnc, &cur.ProxyURL, &cur.TimeoutMS, &cur.SourceKind, &oldEnabled, &created)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, notFound
		}
		if err != nil {
			return nil, err
		}

		merged := in
		if strings.TrimSpace(merged.Name) == "" {
			merged.Name = cur.Name
		}
		if strings.TrimSpace(merged.ProviderType) == "" && strings.TrimSpace(merged.Provider) == "" {
			merged.ProviderType = cur.ProviderType
		}
		if strings.TrimSpace(merged.BaseURL) == "" && strings.TrimSpace(merged.UpstreamURL) == "" {
			merged.BaseURL = cur.BaseURL
		}
		if strings.TrimSpace(merged.AuthMode) == "" {
			merged.AuthMode = cur.AuthMode
		}
		var keepLegacyProxy bool
		merged.ProxyURL, keepLegacyProxy = mergeProxyInput(merged.ProxyURL, cur.ProxyURL, merged.ClearProxy)
		if merged.TimeoutMS == nil {
			tm := cur.TimeoutMS
			if tm <= 0 {
				tm = defaultChannelTimeoutMS
			}
			merged.TimeoutMS = &tm
		}
		if strings.TrimSpace(merged.SourceKind) == "" {
			merged.SourceKind = cur.SourceKind
		}
		if err := s.validateProviderInput(&merged); err != nil {
			return nil, err
		}

		if keepLegacyProxy {
			merged.ProxyURL = cur.ProxyURL
		} else if merged.ClearProxy {
			merged.ProxyURL = ""
		}
		if !sameChannelDestination(merged.BaseURL, merged.ProxyURL, cur.BaseURL, cur.ProxyURL) {
			if err := requireSecretRotation(oldKeyEnc != "" && strings.TrimSpace(merged.APIKey) == "" && !merged.ClearAPIKey,
				oldHeadersEnc != "" && len(merged.CustomHeaders) == 0 && !merged.ClearCustomHeaders); err != nil {
				return nil, err
			}
		}
		keyEnc := oldKeyEnc
		keyHint := cur.APIKeyHint
		if merged.ClearAPIKey {
			keyEnc, keyHint = "", ""
		} else if plain := strings.TrimSpace(merged.APIKey); plain != "" {
			keyEnc, err = s.encryptChannelKey(plain)
			if err != nil {
				return nil, err
			}
			keyHint = maskAPIKey(plain)
		}

		headersEnc := oldHeadersEnc
		if merged.ClearCustomHeaders {
			headersEnc = ""
		} else if len(merged.CustomHeaders) > 0 {
			headersEnc, err = s.encryptCustomHeaders(merged.CustomHeaders)
			if err != nil {
				return nil, err
			}
		}

		enabled := oldEnabled
		if merged.Enabled != nil {
			if *merged.Enabled {
				enabled = 1
			} else {
				enabled = 0
			}
		}

		now := time.Now().Unix()
		if !i.Admin() {
			if _, err := tx.ExecContext(r.Context(), "UPDATE model_providers SET enabled=$1,timeout_ms=$2,updated=$3 WHERE id=$4 AND tenant=$5", enabled, *merged.TimeoutMS, now, id, i.Tenant); err != nil {
				return nil, err
			}
			if in.TimeoutMS != nil {
				if _, err := tx.ExecContext(r.Context(), "UPDATE dynamic_model_channels SET timeout_ms=$1,updated_at=$2 WHERE tenant=$3 AND provider_id=$4", *merged.TimeoutMS, now, i.Tenant, id); err != nil {
					return nil, err
				}
			}
		} else {
			if _, err := tx.ExecContext(r.Context(), `
			UPDATE model_providers SET
				name=$1, provider_type=$2, base_url=$3, api_key_enc=$4, api_key_hint=$5,
				auth_mode=$6, custom_headers_enc=$7, proxy_url=$8, timeout_ms=$9,
				source_kind=$10, enabled=$11, updated=$12
			WHERE id=$13 AND tenant=$14`,
				merged.Name, merged.ProviderType, merged.BaseURL, keyEnc, keyHint,
				merged.AuthMode, headersEnc, merged.ProxyURL, *merged.TimeoutMS,
				merged.SourceKind, enabled, now, id, i.Tenant); err != nil {
				return nil, err
			}

			// Cascade updated credentials, endpoint, headers, proxy, timeout & source_kind to bound channels.
			if _, err := tx.ExecContext(r.Context(), `
			UPDATE dynamic_model_channels SET
				provider_type=$1, upstream_base_url=$2, api_key_enc=$3, api_key_header=$4,
				custom_headers_enc=$5, proxy_url=$6, timeout_ms=$7, source_kind=$8,
				cooldown_until=0, consecutive_failures=0, updated_at=$9
			WHERE tenant=$10 AND provider_id=$11`,
				merged.ProviderType, merged.BaseURL, keyEnc, merged.AuthMode,
				headersEnc, merged.ProxyURL, *merged.TimeoutMS, merged.SourceKind,
				now, i.Tenant, id); err != nil {
				return nil, err
			}
		}
		var chCount, healthyCount int
		_ = tx.QueryRowContext(r.Context(), `SELECT COUNT(*), COUNT(CASE WHEN enabled=1 AND drained=0 AND cooldown_until<=$3 THEN 1 END)
			FROM dynamic_model_channels WHERE tenant=$1 AND provider_id=$2`, i.Tenant, id, now).Scan(&chCount, &healthyCount)

		if err := auditMutation(tx, w, i, "model_provider.update", "model_provider", id, merged.Name,
			auditField("base_url", cur.BaseURL, merged.BaseURL), auditBool("enabled", oldEnabled != 0, enabled != 0)); err != nil {
			return nil, err
		}
		return modelProviderView{
			ID: id, Name: merged.Name, ProviderType: merged.ProviderType, BaseURL: merged.BaseURL,
			HasAPIKey: keyEnc != "", APIKeyHint: keyHint, AuthMode: merged.AuthMode,
			HasCustomHeaders: headersEnc != "", ProxyURL: redactProxyURL(merged.ProxyURL), TimeoutMS: *merged.TimeoutMS,
			SourceKind: merged.SourceKind, SourceLabel: sourceKindDisplayLabel(merged.ProviderType, merged.SourceKind),
			Enabled: enabled != 0, ChannelCount: chCount, HealthyChannelCount: healthyCount,
			CreatedAt: at(created), UpdatedAt: at(now),
		}, nil
	})
}

func (s *Server) deleteModelProvider(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	if err := s.ensureChannelHAMigrated(r.Context()); err != nil {
		return err
	}
	id := r.PathValue("id")
	if !validUUID(id) {
		return notFound
	}
	deleteChannels := r.URL.Query().Get("delete_channels") == "true" || r.URL.Query().Get("delete_channels") == "1"
	return s.mutateOptionalIdem(w, r, i, map[string]any{"id": id, "delete_channels": deleteChannels}, http.StatusOK, func(tx *sql.Tx) (any, error) {
		var name string
		err := tx.QueryRowContext(r.Context(), "SELECT name FROM model_providers WHERE id=$1 AND tenant=$2", id, i.Tenant).Scan(&name)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, notFound
		}
		if err != nil {
			return nil, err
		}
		if deleteChannels {
			if _, err := tx.ExecContext(r.Context(), "DELETE FROM dynamic_model_channels WHERE tenant=$1 AND provider_id=$2", i.Tenant, id); err != nil {
				return nil, err
			}
		} else {
			if _, err := tx.ExecContext(r.Context(), "UPDATE dynamic_model_channels SET provider_id='' WHERE tenant=$1 AND provider_id=$2", i.Tenant, id); err != nil {
				return nil, err
			}
		}
		if _, err := tx.ExecContext(r.Context(), "DELETE FROM model_providers WHERE id=$1 AND tenant=$2", id, i.Tenant); err != nil {
			return nil, err
		}
		if err := auditMutation(tx, w, i, "model_provider.delete", "model_provider", id, name,
			auditField("name", name, "")); err != nil {
			return nil, err
		}
		return map[string]any{"deleted": true, "id": id}, nil
	})
}

// syncModelProviderModels implements POST /api/v1/tenant/model-providers/{id}/sync-models,
// discovering models from the provider's endpoint and batch-binding them under the shared provider credential.
func (s *Server) syncModelProviderModels(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Ops() {
		return denied
	}
	if err := s.ensureChannelHAMigrated(r.Context()); err != nil {
		return err
	}
	id := r.PathValue("id")
	if !validUUID(id) {
		return notFound
	}
	var req struct {
		Models            []string `json:"models"`
		ChannelGroup      string   `json:"channel_group"`
		Priority          *int64   `json:"priority"`
		Weight            *int64   `json:"weight"`
		RetailDiscount    *float64 `json:"retail_discount"`
		WholesaleDiscount *float64 `json:"wholesale_discount"`
		AutoGrant         *bool    `json:"auto_grant"`
		DryRun            bool     `json:"dry_run"`
	}
	if r.ContentLength != 0 {
		raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
		if err != nil || json.Unmarshal(raw, &req) != nil {
			return invalid
		}
	}

	if !req.DryRun && !i.Admin() {
		return denied
	}
	ctx := r.Context()
	var provName, provType, baseURL, keyEnc, authMode, headersEnc, proxyURL, sourceKind string
	var timeoutMS int64
	err := s.DB.QueryRowContext(ctx, `
		SELECT name, provider_type, base_url, api_key_enc, auth_mode, custom_headers_enc, proxy_url, timeout_ms, source_kind
		FROM model_providers WHERE id=$1 AND tenant=$2`, id, i.Tenant).Scan(
		&provName, &provType, &baseURL, &keyEnc, &authMode, &headersEnc, &proxyURL, &timeoutMS, &sourceKind)
	if errors.Is(err, sql.ErrNoRows) {
		return notFound
	}
	if err != nil {
		return err
	}
	apiKey, err := s.decryptChannelKey(keyEnc)
	if err != nil {
		return err
	}
	customHeaders := s.decryptCustomHeaders(headersEnc)

	discovered, err := s.fetchDiscoveredModels(ctx, baseURL, provType, apiKey, authMode, customHeaders, proxyURL, timeoutMS)
	if err != nil {
		return err
	}

	selectedSet := map[string]bool{}
	for _, m := range req.Models {
		if trimmed := strings.TrimSpace(m); trimmed != "" {
			selectedSet[trimmed] = true
		}
	}

	filtered := make([]discoveredModelItem, 0, len(discovered))
	for _, item := range discovered {
		if len(selectedSet) > 0 && !selectedSet[item.UpstreamModel] && !selectedSet[item.PublicName] {
			continue
		}
		filtered = append(filtered, item)
	}
	if req.DryRun {
		respond(w, http.StatusOK, map[string]any{
			"provider_id": id,
			"discovered":  len(discovered),
			"models":      filtered,
		})
		return nil
	}

	retailDisc := 1.0
	if req.RetailDiscount != nil && *req.RetailDiscount >= 0 {
		retailDisc = *req.RetailDiscount
	}
	wholDisc := 1.0
	hasWholDisc := req.WholesaleDiscount != nil && *req.WholesaleDiscount >= 0
	if hasWholDisc {
		wholDisc = *req.WholesaleDiscount
	}
	prio := int64(1)
	if req.Priority != nil && *req.Priority >= 1 && *req.Priority <= 1000 {
		prio = *req.Priority
	}
	weight := int64(100)
	if req.Weight != nil && *req.Weight >= 1 && *req.Weight <= 10000 {
		weight = *req.Weight
	}
	group := strings.TrimSpace(req.ChannelGroup)
	if group == "" {
		group = provName
	}
	if len(group) > 80 {
		group = group[:80]
	}
	sourceKind = inferSourceKind(provType, baseURL, sourceKind)
	autoGrant := syncAutoGrant(req.AutoGrant, sourceKind)
	if timeoutMS <= 0 {
		timeoutMS = defaultChannelTimeoutMS
	}

	return s.mutateOptionalIdem(w, r, i, map[string]any{"provider_id": id, "models": req.Models, "group": group, "auto_grant": autoGrant}, http.StatusOK, func(tx *sql.Tx) (any, error) {
		existingRows, err := tx.QueryContext(ctx, `SELECT upstream_model FROM dynamic_model_channels WHERE tenant=$1 AND provider_id=$2`, i.Tenant, id)
		if err != nil {
			return nil, err
		}
		existing := map[string]bool{}
		for existingRows.Next() {
			var um string
			if existingRows.Scan(&um) == nil {
				existing[um] = true
			}
		}
		existingRows.Close()

		var currentCount int
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM dynamic_model_channels WHERE tenant=$1", i.Tenant).Scan(&currentCount); err != nil {
			return nil, err
		}

		now := time.Now().Unix()
		created := make([]modelChannelView, 0)
		skipped := make([]string, 0)
		for _, item := range filtered {
			if existing[item.UpstreamModel] {
				skipped = append(skipped, item.UpstreamModel)
				continue
			}
			if _, staticExists := s.modelRoute(item.PublicName); staticExists {
				skipped = append(skipped, item.UpstreamModel)
				continue
			}
			if currentCount+len(created) >= maxModelRoutes*4 {
				break
			}
			inMic := floatCNYToMicro(item.OfficialInputCNY1M, retailDisc)
			caMic := floatCNYToMicro(item.OfficialCachedCNY1M, retailDisc)
			outMic := floatCNYToMicro(item.OfficialOutputCNY1M, retailDisc)
			var whIn, whCa, whOut int64
			if hasWholDisc {
				whIn = floatCNYToMicro(item.OfficialInputCNY1M, wholDisc)
				whCa = floatCNYToMicro(item.OfficialCachedCNY1M, wholDisc)
				whOut = floatCNYToMicro(item.OfficialOutputCNY1M, wholDisc)
			}
			inPrice := microToCNYPer1M(inMic)
			caPrice := microToCNYPer1M(caMic)
			outPrice := microToCNYPer1M(outMic)
			inLim := item.InputLimit
			if inLim <= 0 {
				inLim = 128000
			}
			outLim := item.OutputLimit
			if outLim <= 0 {
				outLim = 8192
			}
			proto := item.Protocol
			if proto == "" {
				proto = "chat_completions"
			}
			cid := uuid.NewString()
			if _, err := tx.ExecContext(ctx, `INSERT INTO dynamic_model_channels
				(id,tenant,public_name,display_name,provider_type,protocol,upstream_base_url,upstream_model,api_key_enc,
				priority,weight,input_limit,output_limit,price_version,input_price,cached_price,output_price,
				wholesale_input_micro,wholesale_cached_micro,wholesale_output_micro,auto_grant,
				provider_id,channel_group,source_kind,api_key_header,custom_headers_enc,proxy_url,timeout_ms,
				processor,region,retention,enabled,created_at,updated_at)
				VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,'byok-v1',$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27,'','','',1,$28,$28)`,
				cid, i.Tenant, item.PublicName, item.DisplayName, provType, proto, baseURL, item.UpstreamModel, keyEnc,
				prio, weight, inLim, outLim, inPrice, caPrice, outPrice, whIn, whCa, whOut, autoGrant,
				id, group, sourceKind, authMode, headersEnc, proxyURL, timeoutMS, now); err != nil {
				return nil, err
			}
			clearDynamicRoutePauseInTx(ctx, tx, i.Tenant, item.PublicName)
			if err := grantDynamicModelWithAutoGrant(ctx, tx, i.Tenant, makeModelID(item.PublicName), autoGrant != 0); err != nil {
				return nil, err
			}
			view := modelChannelView{
				ID: cid, PublicName: item.PublicName, DisplayName: item.DisplayName,
				ProviderType: provType, Protocol: proto, UpstreamBaseURL: baseURL, UpstreamModel: item.UpstreamModel,
				Priority: prio, Weight: weight, InputLimit: inLim, OutputLimit: outLim,
				PriceVersion: "byok-v1", InputPrice: inPrice, CachedPrice: caPrice, OutputPrice: outPrice,
				WholesaleInputMicro: whIn, WholesaleCachedMicro: whCa, WholesaleOutputMicro: whOut,
				ProviderID: id, ChannelGroup: group, SourceKind: sourceKind, APIKeyHeader: authMode,
				HasCustomHeaders: headersEnc != "", ProxyURL: proxyURL, TimeoutMS: timeoutMS,
			}
			created = append(created, buildChannelView(s, view, keyEnc, 1, autoGrant, now, now, now))
		}
		if len(created) > 0 {
			_ = auditMutation(tx, w, i, "model_provider.sync_models", "model_provider", id, provName,
				auditField("created", "0", strconv.Itoa(len(created))))
		}
		slices.Sort(skipped)
		return map[string]any{
			"provider_id": id,
			"discovered":  len(discovered),
			"created":     len(created),
			"skipped":     len(skipped),
			"items":       created,
		}, nil
	})
}

func (s *Server) decryptCustomHeaders(enc string) map[string]string {
	if enc == "" {
		return nil
	}
	plain, err := s.decryptChannelKey(enc)
	if err != nil || plain == "" {
		return nil
	}
	var out map[string]string
	if json.Unmarshal([]byte(plain), &out) != nil {
		return nil
	}
	return out
}

func (s *Server) encryptCustomHeaders(headers map[string]string) (string, error) {
	if len(headers) == 0 {
		return "", nil
	}
	raw, err := json.Marshal(headers)
	if err != nil {
		return "", err
	}
	return s.encryptChannelKey(string(raw))
}

func validateCustomHeadersMap(headers map[string]string) error {
	if len(headers) > 16 {
		return fault{400, "INVALID_REQUEST", "自定义请求头数量超过上限（最多 16 个）"}
	}
	for k, v := range headers {
		tk := strings.TrimSpace(k)
		if tk == "" || len(tk) > 128 || len(v) > 2048 || strings.ContainsAny(tk+v, "\r\n\x00") {
			return fault{400, "INVALID_REQUEST", "自定义请求头格式无效"}
		}
	}
	return nil
}

// Only a previously stored credential-bearing proxy can be retained without
// passing input validation. It is still rejected by httpClientForChannel.
func mergeProxyInput(raw, stored string, clear bool) (value string, keepLegacy bool) {
	if strings.TrimSpace(raw) != "" || clear || stored == "" {
		return raw, false
	}
	if u, err := url.Parse(stored); err == nil && u.User != nil {
		return "", true
	}
	return stored, false
}

func redactProxyURL(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	u, err := url.Parse(raw)
	if err != nil {
		redacted := userinfoRegex.ReplaceAllString(raw, "${1}***@")
		if redacted == raw && strings.Contains(raw, "@") {
			return "***"
		}
		return redacted
	}
	if u.User != nil {
		return strings.ToLower(u.Scheme) + "://***@" + u.Host + u.RequestURI()
	}
	return raw
}

func validateProxyURL(raw string, allowLAN bool) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if len(trimmed) > 512 {
		return "", fault{400, "INVALID_PROXY_URL", "代理地址过长"}
	}
	u, err := url.Parse(trimmed)
	if err != nil || u.Hostname() == "" || u.Fragment != "" {
		return "", fault{400, "INVALID_PROXY_URL", "请输入有效的代理地址（如 http://proxy:7890）"}
	}
	if u.User != nil {
		return "", fault{400, "INVALID_PROXY_URL", "代理地址不允许内嵌账号密码"}
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "socks5", "socks5h":
	default:
		return "", fault{400, "INVALID_PROXY_URL", "代理协议仅支持 http、https 或 socks5"}
	}
	if err := checkOutboundHost(u.Hostname(), allowLAN); err != nil {
		return "", fault{400, "INVALID_PROXY_URL", "代理地址被安全策略拦截（禁止云元数据、链路本地或未授权内网地址）"}
	}
	return trimmed, nil
}
