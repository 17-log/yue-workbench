package management

import (
	"database/sql"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/17-log/yue-workbench/internal/ledger"
	"github.com/17-log/yue-workbench/protocol"
)

type reviewEvidence struct {
	Evidence string `json:"evidence_sha256"`
	Reason   string `json:"reason"`
}

func (e reviewEvidence) valid() bool {
	return bounded(e.Reason, 1000) && protocol.IsSHA256(e.Evidence) && e.Evidence != strings.Repeat("0", 64)
}

func (s *Server) routeDigest() string {
	return modelRouteDigest(s.primaryModel(), s.Config.Demo)
}

func modelRouteDigest(route modelRoute, demo bool) string {
	return protocol.SHA([]byte(j(struct {
		Model, Endpoint, Adapter string
		InputLimit, OutputLimit  int64
		Demo, CountInput         bool
	}{route.Name, route.Responses, meteringVersion, route.InputLimit, route.OutputLimit, demo, route.Counter != ""})))
}

func (s *Server) billingReviewQueue(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !s.canManageFinance(i) {
		return denied
	}
	status := r.URL.Query().Get("status")
	id := r.URL.Query().Get("request_id")
	if (status != "" && status != "reviewed" && status != "pending") || (id != "" && !validUUID(id)) {
		return invalid
	}
	if status == "reviewed" {
		return s.queryList(w, `SELECT u.id AS request_id,u.route AS model,u.month,u.price_id AS price_version,u.member_name,
			u.provider_attempt_id,u.reserved AS reservation_micro_cny,d.charge AS charge_micro_cny,d.evidence_sha256,d.reason,d.created,
			o.calculated AS observed_amount_micro_cny,o.input_tokens,o.cached_tokens,o.output_tokens,o.reasoning_tokens
			FROM usage_manual_resolutions d JOIN usage_requests u ON u.id=d.request_id LEFT JOIN usage_late_observations o ON o.request_id=u.id
			WHERE u.tenant=$1 AND ($2='' OR u.id=$2) ORDER BY d.created DESC,u.id DESC LIMIT 100`, i.Tenant, id)
	}
	now := time.Now()
	return s.queryList(w, `SELECT u.id AS request_id,u.route AS model,u.month,u.price_id AS price_version,u.member_name,
		u.provider_attempt_id,u.reserved AS reservation_micro_cny,COALESCE(o.created,u.created) AS created,
		CASE WHEN COALESCE(o.created,u.created)<=$3 THEN 'escalated'
		     WHEN COALESCE(o.created,u.created)<=$4 THEN 'warning' ELSE 'pending' END AS priority
		FROM usage_requests u LEFT JOIN usage_settlement_outbox o ON o.request_id=u.id AND o.state='reconciliation_required'
		WHERE u.tenant=$1 AND ($2='' OR u.id=$2) AND u.state='reconciliation_required'
		ORDER BY COALESCE(o.created,u.created),u.id LIMIT 100`, i.Tenant, id, now.Add(-24*time.Hour).Unix(), now.Add(-10*time.Minute).Unix())
}

func (s *Server) resolveBillingReview(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !s.canManageFinance(i) {
		return denied
	}
	var q struct {
		reviewEvidence
		Charge string `json:"charge_micro_cny"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	id := r.PathValue("id")
	q.Reason = strings.TrimSpace(q.Reason)
	if s.Config.SelfHosted {
		if q.Reason == "" {
			q.Reason = "自部署管理员复核释放"
		}
		if strings.TrimSpace(q.Evidence) == "" {
			q.Evidence = protocol.SHA([]byte("self-hosted-review:" + id + ":" + i.Member + ":" + q.Reason))
		}
		if q.Charge == "" {
			q.Charge = "0"
		}
	}
	charge, err := strconv.ParseInt(q.Charge, 10, 64)
	if !validUUID(id) || !q.reviewEvidence.valid() || err != nil || charge < 0 || q.Charge != amount(charge) {
		return invalid
	}
	return s.mutate(w, r, i, q, func(tx *sql.Tx) (any, error) {
		if err := s.requireBillingStorage(r.Context(), tx); err != nil {
			return nil, err
		}
		decision := ledger.ManualResolution{Actor: i.Member, Evidence: q.Evidence, Reason: q.Reason, Charge: charge}
		err := s.Ledger().ResolveUnknownInTx(r.Context(), tx, i.Tenant, id, decision, time.Now())
		switch {
		case errors.Is(err, ledger.ErrUsage):
			return nil, fault{422, "CHARGE_EXCEEDS_RESERVATION", "客户扣费必须在原预留金额以内"}
		case errors.Is(err, ledger.ErrConflict):
			return nil, fault{409, "USAGE_REVIEW_CLOSED", "请求已处理或当前不在待核对状态"}
		case err != nil:
			return nil, err
		}
		return map[string]string{"request_id": id, "state": "settled", "charge_micro_cny": q.Charge},
			audit(tx, i, "wallet.usage.resolve", id, q.Reason)
	})
}

func (s *Server) billingRouteForReview(r *http.Request, i Identity) (modelRoute, error) {
	route, err := s.pricingRoute(r)
	id := strings.TrimSpace(r.URL.Query().Get("model_id"))
	modelParam := strings.TrimSpace(r.URL.Query().Get("model"))
	if err == nil && modelParam == "" && (id != "" || route.Name != "" && route.Name != "yue-unconfigured") {
		return route, nil
	}
	registered, regErr := s.registeredModelsForTenant(r.Context(), s.DB, i.Tenant)
	if regErr == nil {
		for _, cand := range registered {
			if (id != "" && (makeModelID(cand.Name) == id || cand.Name == id)) ||
				(modelParam != "" && cand.Name == modelParam) ||
				(id == "" && modelParam == "" && (route.Name == "" || route.Name == "yue-unconfigured")) {
				return cand, nil
			}
		}
	}
	if err != nil {
		return route, err
	}
	return route, nil
}

func (s *Server) currentBillingRoute(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !s.canManagePricing(i) {
		return denied
	}
	route, err := s.billingRouteForReview(r, i)
	if err != nil {
		return err
	}
	now := time.Now()
	price, err := s.priceForRoute(r.Context(), s.DB, route, now)
	if err != nil {
		return err
	}
	var trigger, reason string
	var incidents, unresolved int64
	err = s.DB.QueryRowContext(r.Context(), `SELECT p.event_id,COALESCE(latest.reason,'legacy_pause'),COUNT(u.id),
		COUNT(CASE WHEN u.state NOT IN ('settled','released') OR i.tenant IS NOT NULL THEN 1 END)
		+ CASE WHEN latest.id IS NULL THEN 1 ELSE 0 END
		FROM (SELECT route,tenant,event_id FROM route_pauses WHERE route=$1 AND tenant IN ($2,'')
			ORDER BY CASE WHEN tenant=$2 THEN 0 ELSE 1 END LIMIT 1) p
		LEFT JOIN route_pause_events latest ON latest.id=p.event_id AND latest.route=p.route AND latest.review IS NULL
		LEFT JOIN route_pause_events e ON e.route=p.route AND e.review IS NULL
		LEFT JOIN usage_requests u ON u.id=e.request_id AND (p.tenant='' OR u.tenant=p.tenant)
		LEFT JOIN ledger_incidents i ON i.tenant=u.tenant
		GROUP BY p.event_id,latest.id,latest.reason`, route.Name, i.Tenant).Scan(&trigger, &reason, &incidents, &unresolved)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	var lastReview any
	var evidence, reviewPrice, reviewedRoute string
	var reviewedAt int64
	err = s.DB.QueryRowContext(r.Context(), `SELECT evidence_sha256,price_id,route_sha256,created FROM route_reviews r
		WHERE r.route=$1 AND EXISTS (SELECT 1 FROM route_pause_events e JOIN usage_requests u ON u.id=e.request_id
			WHERE e.id=r.trigger AND u.tenant=$2) ORDER BY created DESC,id DESC LIMIT 1`, route.Name, i.Tenant).Scan(&evidence, &reviewPrice, &reviewedRoute, &reviewedAt)
	if err == nil {
		lastReview = map[string]string{"evidence_sha256": evidence, "price_version_id": reviewPrice, "route_sha256": reviewedRoute,
			"created": time.UnixMicro(reviewedAt).UTC().Format(time.RFC3339Nano)}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	respond(w, 200, map[string]any{"model": route.Name, "configured": s.Config.Demo || s.Config.SelfHosted || route.Responses != "" || route.ChatURL != "" || route.Dynamic,
		"paused": trigger != "", "pause_id": trigger, "pause_reason": reason, "incident_count": incidents,
		"pending_review_count": unresolved, "price_version_id": price.ID, "metering_adapter_version": meteringVersion, "route_sha256": modelRouteDigest(route, s.Config.Demo),
		"input_limit": route.InputLimit, "output_limit": route.OutputLimit, "count_input": route.Counter != "", "last_review": lastReview})
	return nil
}

func (s *Server) openBillingRouteIncidents(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !s.canManagePricing(i) {
		return denied
	}
	route, err := s.billingRouteForReview(r, i)
	if err != nil {
		return err
	}
	return s.queryList(w, `SELECT e.reason,e.created,u.id AS request_id,u.state,u.price_id AS price_version,
		u.reserved AS reservation_micro_cny,u.amount AS charge_micro_cny,COALESCE(o.calculated,u.calculated) AS calculated_micro_cny
		FROM route_pause_events e JOIN usage_requests u ON u.id=e.request_id
		LEFT JOIN usage_late_observations o ON o.request_id=u.id WHERE e.route=$1 AND e.review IS NULL
		AND ($2='' OR u.tenant=$2)
		ORDER BY e.created DESC,e.id DESC LIMIT 100`, route.Name, i.Tenant)
}

func (s *Server) reviewBillingRoute(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !s.canManagePricing(i) {
		return s.auditDenied(w, r, i, "platform.billing.route.revalidated")
	}
	route, err := s.billingRouteForReview(r, i)
	if err != nil {
		return err
	}
	if !s.Config.Demo && !s.Config.SelfHosted && route.Responses == "" && route.ChatURL == "" && !route.Dynamic {
		return fault{422, "MODEL_UNCONFIGURED", "模型路由尚未配置"}
	}
	var q struct {
		reviewEvidence
		Trigger string `json:"pause_id"`
		Price   string `json:"price_version_id"`
		Route   string `json:"route_sha256"`
	}
	if r.ContentLength != 0 {
		if err := decode(w, r, &q); err != nil {
			return err
		}
	}
	q.Reason = strings.TrimSpace(q.Reason)
	if s.Config.SelfHosted {
		if q.Trigger == "" {
			err := s.DB.QueryRowContext(r.Context(), `SELECT event_id FROM route_pauses WHERE route=$1 AND tenant IN ($2,'')
				ORDER BY CASE WHEN tenant=$2 THEN 0 ELSE 1 END LIMIT 1`, route.Name, i.Tenant).Scan(&q.Trigger)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return err
			}
		}
		if q.Price == "" {
			if p, pErr := s.priceForRoute(r.Context(), s.DB, route, time.Now()); pErr == nil {
				q.Price = p.ID
			}
		}
		if q.Route == "" {
			q.Route = modelRouteDigest(route, s.Config.Demo)
		}
		if q.Reason == "" {
			q.Reason = "自部署管理员恢复路由"
		}
		if strings.TrimSpace(q.Evidence) == "" {
			q.Evidence = protocol.SHA([]byte("self-hosted-route-review:" + route.Name + ":" + q.Trigger + ":" + i.Member))
		}
	}
	if !validUUID(q.Trigger) || !bounded(q.Price, 200) || !protocol.IsSHA256(q.Route) || !q.reviewEvidence.valid() {
		return invalid
	}
	var input any = q
	if route.Name != s.Config.Model {
		input = []any{route.Name, q}
	}
	return s.mutate(w, r, i, input, func(tx *sql.Tx) (any, error) {
		ctx := r.Context()
		if err := s.dialect.Lock(ctx, tx, "billing-route", route.Name); err != nil {
			return nil, err
		}
		now := time.Now()
		price, err := s.priceForRoute(ctx, tx, route, now)
		if err != nil {
			return nil, err
		}
		if price.ID != q.Price {
			return nil, fault{409, "ROUTE_PRICE_CHANGED", "当前价格版本已变更，请按当前价格重新认证"}
		}
		if q.Route != modelRouteDigest(route, s.Config.Demo) {
			return nil, fault{409, "ROUTE_CONFIGURATION_CHANGED", "路由配置已变更，请按当前配置重新认证"}
		}
		review := ledger.RouteReview{
			Tenant: i.Tenant,
			Route:  route.Name, Trigger: q.Trigger, Actor: i.Member, Price: price.ID, Adapter: meteringVersion, RouteDigest: q.Route,
			Evidence: q.Evidence, Reason: q.Reason, InputLimit: route.InputLimit, OutputLimit: route.OutputLimit, CountInput: route.Counter != "",
		}
		err = s.Ledger().ReviewRouteInTx(ctx, tx, review, now)
		switch {
		case errors.Is(err, ledger.ErrConflict):
			return nil, fault{409, "ROUTE_PAUSE_CHANGED", "路由暂停记录已变更，请刷新后核对"}
		case errors.Is(err, ledger.ErrUnresolvedRoute):
			return nil, fault{409, "ROUTE_REVIEW_PENDING", "仍有导致暂停的账务待核对，或相关企业账本未通过对账"}
		case err != nil:
			return nil, err
		}
		return map[string]any{"paused": false, "pause_id": q.Trigger, "price_version_id": price.ID},
			audit(tx, i, "platform.billing.route.revalidated", q.Trigger, q.Reason)
	})
}

func (s *Server) releaseAllBillingReviews(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !s.canManageFinance(i) {
		return denied
	}
	var q struct {
		Reason string `json:"reason"`
	}
	if r.ContentLength != 0 {
		if err := decode(w, r, &q); err != nil {
			return err
		}
	}
	reason := strings.TrimSpace(q.Reason)
	if reason == "" {
		reason = "一键释放异常预留（0 元结案）"
	}
	if !bounded(reason, 1000) {
		return invalid
	}
	return s.mutateOptionalIdem(w, r, i, map[string]string{"reason": reason}, http.StatusOK, func(tx *sql.Tx) (any, error) {
		ctx := r.Context()
		if err := s.requireBillingStorage(ctx, tx); err != nil {
			return nil, err
		}
		rows, err := tx.QueryContext(ctx, `
			SELECT id FROM usage_requests
			WHERE tenant=$1 AND state='reconciliation_required'
			ORDER BY created, id LIMIT 500`, i.Tenant)
		if err != nil {
			return nil, err
		}
		var ids []string
		for rows.Next() {
			var id string
			if err := rows.Scan(&id); err != nil {
				rows.Close()
				return nil, err
			}
			ids = append(ids, id)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()

		now := time.Now()
		l := s.Ledger()
		for _, reqID := range ids {
			evidence := protocol.SHA([]byte("release-all:" + reqID + ":" + i.Member + ":" + reason))
			decision := ledger.ManualResolution{
				Actor:    i.Member,
				Evidence: evidence,
				Reason:   reason,
				Charge:   0,
			}
			if err := l.ResolveUnknownInTx(ctx, tx, i.Tenant, reqID, decision, now); err != nil && !errors.Is(err, ledger.ErrConflict) {
				return nil, err
			}
		}
		// In self-hosted single-tenant mode, also unpause dynamic routes once all reconciliation items are cleared.
		if s.Config.SelfHosted {
			if _, err := tx.ExecContext(ctx, `
				DELETE FROM route_pauses
				WHERE tenant IN ($1, '') AND NOT EXISTS (
					SELECT 1 FROM usage_requests u
					WHERE u.tenant=$1 AND u.route=route_pauses.route AND u.state NOT IN ('settled','released')
				)`, i.Tenant); err != nil {
				return nil, err
			}
		}
		if err := auditMutation(tx, w, i, "wallet.usage.release_all", "tenant", i.Tenant, reason,
			auditField("released_count", "0", strconv.Itoa(len(ids)))); err != nil {
			return nil, err
		}
		if ids == nil {
			ids = []string{}
		}
		return map[string]any{"released": len(ids), "released_count": len(ids), "request_ids": ids}, nil
	})
}

func (s *Server) unpauseTenantRoute(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !s.canManagePricing(i) && !(s.Config.SelfHosted && i.Admin()) {
		return denied
	}
	target := strings.TrimSpace(r.PathValue("model"))
	if target == "" {
		return invalid
	}
	var q struct {
		Reason string `json:"reason"`
	}
	if r.ContentLength != 0 {
		if err := decode(w, r, &q); err != nil {
			return err
		}
	}
	reason := strings.TrimSpace(q.Reason)
	if reason == "" {
		reason = "解除模型路由暂停"
	}
	return s.mutateOptionalIdem(w, r, i, map[string]string{"model": target, "reason": reason}, http.StatusOK, func(tx *sql.Tx) (any, error) {
		ctx := r.Context()
		routeName := target
		if registered, err := s.registeredModelsForTenant(ctx, tx, i.Tenant); err == nil {
			for _, cand := range registered {
				if cand.Name == target || makeModelID(cand.Name) == target {
					routeName = cand.Name
					break
				}
			}
		}
		if err := s.dialect.Lock(ctx, tx, "billing-route", routeName); err != nil {
			return nil, err
		}
		if err := ledger.ClearTenantRoutePause(ctx, tx, i.Tenant, routeName); err != nil {
			return nil, err
		}
		if s.Config.SelfHosted || i.Role == "pricing" {
			if err := ledger.ClearTenantRoutePause(ctx, tx, "", routeName); err != nil {
				return nil, err
			}
		}
		if err := auditMutation(tx, w, i, "route.unpause", "model_route", routeName, reason,
			auditBool("paused", true, false)); err != nil {
			return nil, err
		}
		return map[string]any{"model": routeName, "paused": false, "released": true}, nil
	})
}
