package management

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/17-log/yue-workbench/internal/ledger"
)

type notificationSettingsView struct {
	WebhookProvider       string `json:"webhook_provider"`
	WebhookURL            string `json:"webhook_url"`
	WebhookSecret         string `json:"webhook_secret"`
	HasWebhookSecret      bool   `json:"has_webhook_secret"`
	HasSecret             bool   `json:"has_secret"`
	NotifyQuota80         bool   `json:"notify_quota_80"`
	NotifyQuota100        bool   `json:"notify_quota_100"`
	NotifyBudgetRequest   bool   `json:"notify_budget_request"`
	NotifyChannelFailover bool   `json:"notify_channel_failover"`
}

type notificationRecord struct {
	notificationSettingsView
	secretPlain string
}

func (s *Server) readNotificationRecord(ctx context.Context, db queryer, tenant string) (notificationRecord, error) {
	defaultProvider := s.Caps().DefaultWebhookProvider
	if defaultProvider == "" {
		defaultProvider = "generic"
	}
	rec := notificationRecord{
		notificationSettingsView: notificationSettingsView{
			WebhookProvider:       defaultProvider,
			NotifyQuota80:         true,
			NotifyQuota100:        true,
			NotifyBudgetRequest:   true,
			NotifyChannelFailover: true,
		},
	}
	var secretEnc string
	var q80, q100, bReq, chFail int
	err := db.QueryRowContext(ctx, `
		SELECT webhook_provider, webhook_url, webhook_secret_enc,
		       notify_quota_80, notify_quota_100, notify_budget_request, notify_channel_failover
		FROM tenant_notification_settings WHERE tenant=$1`, tenant).
		Scan(&rec.WebhookProvider, &rec.WebhookURL, &secretEnc, &q80, &q100, &bReq, &chFail)
	if errors.Is(err, sql.ErrNoRows) {
		return rec, nil
	}
	if err != nil {
		return rec, err
	}
	rec.HasWebhookSecret = secretEnc != ""
	rec.HasSecret = secretEnc != ""
	if secretEnc != "" {
		if plain, decErr := s.decryptChannelKey(secretEnc); decErr == nil {
			rec.secretPlain = plain
		}
	}
	rec.NotifyQuota80 = q80 != 0
	rec.NotifyQuota100 = q100 != 0
	rec.NotifyBudgetRequest = bReq != 0
	rec.NotifyChannelFailover = chFail != 0
	return rec, nil
}

func (s *Server) validateWebhookURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", nil
	}
	if len(raw) > 1024 {
		return "", invalid
	}
	allowLAN := s.Config.SelfHosted || s.Config.AllowLANHTTP
	if err := ValidateOutboundURL(raw, allowLAN); err != nil {
		return "", fault{400, "INVALID_WEBHOOK_URL", "Webhook 地址无效或被安全策略拦截（禁止访问云元数据与保留内网地址）"}
	}
	return raw, nil
}

func normalizeWebhookProvider(raw string) (string, error) {
	p := strings.ToLower(strings.TrimSpace(raw))
	if p == "" {
		return "dingtalk", nil
	}
	switch p {
	case "dingtalk", "wecom", "feishu", "generic":
		return p, nil
	default:
		return "", fault{400, "INVALID_WEBHOOK_PROVIDER", "通知渠道仅支持 dingtalk、wecom、feishu 或 generic"}
	}
}

func (s *Server) getNotificationSettings(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	rec, err := s.readNotificationRecord(r.Context(), s.DB, i.Tenant)
	if err != nil {
		return err
	}
	respond(w, http.StatusOK, rec.notificationSettingsView)
	return nil
}

func (s *Server) updateNotificationSettings(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	var q struct {
		WebhookProvider       *string `json:"webhook_provider"`
		WebhookURL            *string `json:"webhook_url"`
		WebhookSecret         *string `json:"webhook_secret"`
		ClearWebhookSecret    bool    `json:"clear_webhook_secret"`
		NotifyQuota80         *bool   `json:"notify_quota_80"`
		NotifyQuota100        *bool   `json:"notify_quota_100"`
		NotifyBudgetRequest   *bool   `json:"notify_budget_request"`
		NotifyChannelFailover *bool   `json:"notify_channel_failover"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}

	digestIn := q
	digestIn.WebhookSecret = nil
	return s.mutateOptionalIdem(w, r, i, digestIn, http.StatusOK, func(tx *sql.Tx) (any, error) {
		ctx := r.Context()
		cur, err := s.readNotificationRecord(ctx, tx, i.Tenant)
		if err != nil {
			return nil, err
		}
		var secretEnc string
		_ = tx.QueryRowContext(ctx, "SELECT webhook_secret_enc FROM tenant_notification_settings WHERE tenant=$1", i.Tenant).Scan(&secretEnc)

		provider := cur.WebhookProvider
		if q.WebhookProvider != nil {
			provider, err = normalizeWebhookProvider(*q.WebhookProvider)
			if err != nil {
				return nil, err
			}
		}
		webhookURL := cur.WebhookURL
		if q.WebhookURL != nil {
			webhookURL, err = s.validateWebhookURL(*q.WebhookURL)
			if err != nil {
				return nil, err
			}
		}
		if q.ClearWebhookSecret {
			secretEnc = ""
		} else if q.WebhookSecret != nil && strings.TrimSpace(*q.WebhookSecret) != "" {
			secret := strings.TrimSpace(*q.WebhookSecret)
			if len(secret) > 512 {
				return nil, invalid
			}
			secretEnc, err = s.encryptChannelKey(secret)
			if err != nil {
				return nil, err
			}
		}
		q80 := cur.NotifyQuota80
		if q.NotifyQuota80 != nil {
			q80 = *q.NotifyQuota80
		}
		q100 := cur.NotifyQuota100
		if q.NotifyQuota100 != nil {
			q100 = *q.NotifyQuota100
		}
		bReq := cur.NotifyBudgetRequest
		if q.NotifyBudgetRequest != nil {
			bReq = *q.NotifyBudgetRequest
		}
		chFail := cur.NotifyChannelFailover
		if q.NotifyChannelFailover != nil {
			chFail = *q.NotifyChannelFailover
		}

		boolToInt := func(v bool) int {
			if v {
				return 1
			}
			return 0
		}
		now := time.Now().Unix()
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO tenant_notification_settings(
				tenant, webhook_provider, webhook_url, webhook_secret_enc,
				notify_quota_80, notify_quota_100, notify_budget_request, notify_channel_failover, updated_at
			) VALUES($1, $2, $3, $4, $5, $6, $7, $8, $9)
			ON CONFLICT(tenant) DO UPDATE SET
				webhook_provider=excluded.webhook_provider,
				webhook_url=excluded.webhook_url,
				webhook_secret_enc=excluded.webhook_secret_enc,
				notify_quota_80=excluded.notify_quota_80,
				notify_quota_100=excluded.notify_quota_100,
				notify_budget_request=excluded.notify_budget_request,
				notify_channel_failover=excluded.notify_channel_failover,
				updated_at=excluded.updated_at`,
			i.Tenant, provider, webhookURL, secretEnc,
			boolToInt(q80), boolToInt(q100), boolToInt(bReq), boolToInt(chFail), now); err != nil {
			return nil, err
		}
		if err := auditMutation(tx, w, i, "notification.update", "tenant", i.Tenant, provider,
			auditField("webhook_provider", cur.WebhookProvider, provider)); err != nil {
			return nil, err
		}
		return notificationSettingsView{
			WebhookProvider:       provider,
			WebhookURL:            webhookURL,
			WebhookSecret:         "",
			HasWebhookSecret:      secretEnc != "",
			NotifyQuota80:         q80,
			NotifyQuota100:        q100,
			NotifyBudgetRequest:   bReq,
			NotifyChannelFailover: chFail,
		}, nil
	})
}

func (s *Server) testNotificationSettings(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	var q struct {
		WebhookProvider string `json:"webhook_provider"`
		WebhookURL      string `json:"webhook_url"`
		WebhookSecret   string `json:"webhook_secret"`
	}
	if r.ContentLength != 0 {
		if err := decode(w, r, &q); err != nil {
			return err
		}
	}
	rec, err := s.readNotificationRecord(r.Context(), s.DB, i.Tenant)
	if err != nil {
		return err
	}
	provider := rec.WebhookProvider
	if strings.TrimSpace(q.WebhookProvider) != "" {
		provider, err = normalizeWebhookProvider(q.WebhookProvider)
		if err != nil {
			return err
		}
	}
	targetURL := rec.WebhookURL
	if strings.TrimSpace(q.WebhookURL) != "" {
		targetURL, err = s.validateWebhookURL(q.WebhookURL)
		if err != nil {
			return err
		}
	}
	if targetURL == "" {
		return fault{422, "WEBHOOK_NOT_CONFIGURED", "请先配置并保存有效的 Webhook 地址"}
	}
	secret := rec.secretPlain
	if strings.TrimSpace(q.WebhookSecret) != "" {
		secret = strings.TrimSpace(q.WebhookSecret)
	}

	title := fmt.Sprintf("【%s】企业 AI 工作台通知连通测试", i.TenantName)
	content := fmt.Sprintf("### %s\n- **企业**：%s\n- **触发人**：%s\n- **状态**：Webhook 告警与审批通知通道连接正常\n- **工作台**：%s",
		title, i.TenantName, i.Name, s.Config.PublicURL)
	if err := s.sendWebhookPayload(r.Context(), provider, targetURL, secret, "notification.test", i.TenantName, title, content); err != nil {
		return fault{502, "WEBHOOK_DELIVERY_FAILED", err.Error()}
	}
	respond(w, http.StatusOK, map[string]any{"ok": true, "message": "测试通知发送成功"})
	return nil
}

func (s *Server) sendWebhookPayload(ctx context.Context, provider, targetURL, secret, event, tenantName, title, markdown string) error {
	cctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()

	finalURL := targetURL
	var bodyObj any
	headers := map[string]string{"Content-Type": "application/json; charset=utf-8"}

	switch provider {
	case "dingtalk":
		if secret != "" {
			ts := strconv.FormatInt(time.Now().UnixMilli(), 10)
			mac := hmac.New(sha256.New, []byte(secret))
			mac.Write([]byte(ts + "\n" + secret))
			sign := url.QueryEscape(base64.StdEncoding.EncodeToString(mac.Sum(nil)))
			sep := "?"
			if strings.Contains(finalURL, "?") {
				sep = "&"
			}
			finalURL = finalURL + sep + "timestamp=" + ts + "&sign=" + sign
		}
		bodyObj = map[string]any{
			"msgtype": "markdown",
			"markdown": map[string]string{
				"title": title,
				"text":  markdown,
			},
		}
	case "wecom":
		bodyObj = map[string]any{
			"msgtype": "markdown",
			"markdown": map[string]string{
				"content": markdown,
			},
		}
	case "feishu":
		payload := map[string]any{
			"msg_type": "text",
			"content": map[string]string{
				"text": markdown,
			},
		}
		if secret != "" {
			ts := strconv.FormatInt(time.Now().Unix(), 10)
			mac := hmac.New(sha256.New, []byte(ts+"\n"+secret))
			payload["timestamp"] = ts
			payload["sign"] = base64.StdEncoding.EncodeToString(mac.Sum(nil))
		}
		bodyObj = payload
	default:
		bodyObj = map[string]any{
			"event":     event,
			"tenant":    tenantName,
			"title":     title,
			"message":   markdown,
			"timestamp": time.Now().UTC().Format(time.RFC3339),
		}
	}

	raw, err := json.Marshal(bodyObj)
	if err != nil {
		return err
	}
	if provider == "generic" && secret != "" {
		mac := hmac.New(sha256.New, []byte(secret))
		mac.Write(raw)
		headers["X-YUE-Signature"] = "sha256=" + hex.EncodeToString(mac.Sum(nil))
	}

	allowLAN := s.Config.SelfHosted || s.Config.AllowLANHTTP
	if err := ValidateOutboundURL(finalURL, allowLAN); err != nil {
		return fmt.Errorf("Webhook 地址被安全策略拦截: %v", err)
	}
	req, err := http.NewRequestWithContext(cctx, http.MethodPost, finalURL, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	client := SafeHTTPClient(8*time.Second, allowLAN)
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("Webhook 请求失败: %v", err)
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("Webhook 返回 HTTP %d", resp.StatusCode)
	}
	return nil
}

// ScheduleQuotaThresholdCheck skips duplicate checks and never waits for a worker.
func (s *Server) ScheduleQuotaThresholdCheck(tenant, onlyMember string) {
	if s.serverState == nil || s.notifyCtx == nil {
		return
	}
	key := "quota:" + tenant + "\x00" + onlyMember
	s.notifyInFlightMu.Lock()
	defer s.notifyInFlightMu.Unlock()
	if _, busy := s.notifyInFlight[key]; busy || s.notifyCtx.Err() != nil {
		return
	}
	select {
	case s.notifySem <- struct{}{}:
	default:
		return
	}
	s.notifyInFlight[key] = struct{}{}
	s.notifyWG.Add(1)
	go func() {
		defer s.notifyWG.Done()
		defer s.finishNotification(key)
		defer func() { <-s.notifySem }()
		runCtx, cancel := context.WithTimeout(s.notifyCtx, 15*time.Second)
		defer cancel()
		s.CheckAndNotifyQuotaThresholds(runCtx, tenant, onlyMember)
	}()
}

func (s *Server) finishNotification(key string) {
	s.notifyInFlightMu.Lock()
	delete(s.notifyInFlight, key)
	s.notifyInFlightMu.Unlock()
}

func (s *Server) dispatchTenantEventOnce(ctx context.Context, tenant, eventKey, eventType, title, markdown string, checkEnabled func(notificationRecord) bool) {
	if s.serverState != nil {
		key := "dispatch:" + tenant + "\x00" + eventKey
		s.notifyInFlightMu.Lock()
		if _, busy := s.notifyInFlight[key]; busy {
			s.notifyInFlightMu.Unlock()
			return
		}
		s.notifyInFlight[key] = struct{}{}
		s.notifyInFlightMu.Unlock()
		defer s.finishNotification(key)
	}

	db := s.readDB()
	var sent bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM notification_dispatches WHERE tenant=$1 AND event_key=$2)`, tenant, eventKey).Scan(&sent); err != nil || sent {
		return
	}
	rec, err := s.readNotificationRecord(ctx, db, tenant)
	if err != nil || rec.WebhookURL == "" || !checkEnabled(rec) {
		return
	}
	var tenantName string
	if err := db.QueryRowContext(ctx, "SELECT name FROM tenants WHERE id=$1", tenant).Scan(&tenantName); err != nil {
		return
	}
	if sendErr := s.sendWebhookPayload(ctx, rec.WebhookProvider, rec.WebhookURL, rec.secretPlain, eventType, tenantName, title, markdown); sendErr != nil {
		slog.Warn("webhook notification delivery failed", "tenant", tenant, "event_type", eventType, "error", sanitizeErrorForLog(sendErr))
		return
	}
	if _, err := s.DB.ExecContext(ctx, `INSERT INTO notification_dispatches(tenant, event_key, sent_at)
        VALUES($1, $2, $3) ON CONFLICT(tenant, event_key) DO NOTHING`, tenant, eventKey, time.Now().Unix()); err != nil {
		slog.Warn("webhook delivery record failed", "tenant", tenant, "event_type", eventType, "error", sanitizeErrorForLog(err))
	}
}

func formatCNYFromMicro(micro int64) string {
	return fmt.Sprintf("¥%.2f", float64(micro)/1_000_000.0)
}

func init() {
	OnChannelFailover = func(s *Server, tenant, publicName, failedChannelID, backupChannelID, reason string) {
		if s == nil || s.DB == nil {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		s.NotifyChannelFailover(ctx, tenant, publicName, s.channelAlertLabel(ctx, tenant, failedChannelID), s.channelAlertLabel(ctx, tenant, backupChannelID), reason)
	}
}

func (s *Server) channelAlertLabel(ctx context.Context, tenant, channelID string) string {
	if channelID == "" {
		return "未知线路"
	}
	var disp, prov string
	if err := s.DB.QueryRowContext(ctx, `SELECT display_name, provider_type FROM dynamic_model_channels WHERE id=$1 AND tenant=$2`, channelID, tenant).Scan(&disp, &prov); err == nil && strings.TrimSpace(disp) != "" {
		if strings.TrimSpace(prov) != "" {
			return fmt.Sprintf("%s (%s)", strings.TrimSpace(disp), strings.TrimSpace(prov))
		}
		return strings.TrimSpace(disp)
	}
	return channelID
}

// NotifyChannelFailover sends an alert when a primary model channel fails over to a backup channel.
func (s *Server) NotifyChannelFailover(ctx context.Context, tenant, modelName, primaryChannel, backupChannel, reason string) {
	bucket := time.Now().Unix() / 300 // at most once per 5 minutes per model+channel pair
	eventKey := fmt.Sprintf("failover:%s:%s:%d", modelName, primaryChannel, bucket)
	title := fmt.Sprintf("【模型容灾切换】%s 已自动切换备用线路", modelName)
	body := fmt.Sprintf("### %s\n- **模型**：`%s`\n- **主线路**：%s\n- **接管备用线路**：%s\n- **异常原因**：%s",
		title, modelName, primaryChannel, backupChannel, reason)
	s.dispatchTenantEventOnce(ctx, tenant, eventKey, "channel.failover", title, body, func(r notificationRecord) bool {
		return r.NotifyChannelFailover
	})
}

// CheckAndNotifyQuotaThresholds checks 80% and 100% monthly quota thresholds for members and the tenant.
func (s *Server) CheckAndNotifyQuotaThresholds(ctx context.Context, tenant, onlyMember string) {
	rec, err := s.readNotificationRecord(ctx, s.readDB(), tenant)
	if err != nil || rec.WebhookURL == "" || (!rec.NotifyQuota80 && !rec.NotifyQuota100) {
		return
	}
	var tzName, tenantName string
	if err := s.readDB().QueryRowContext(ctx, "SELECT billing_timezone, name FROM tenants WHERE id=$1", tenant).Scan(&tzName, &tenantName); err != nil {
		return
	}
	zone, err := loadBillingLocation(tzName)
	if err != nil {
		return
	}
	month := billingMonth(time.Now(), zone)

	// Check tenant monthly cap threshold.
	var tCap sql.NullInt64
	var tSpent, tReserved int64
	if err := s.readDB().QueryRowContext(ctx, `
		SELECT `+ledger.EffectiveCap("w.cap")+`, COALESCE(p.spent,0), COALESCE(p.reserved,0)
		FROM wallets w
		LEFT JOIN periods p ON p.tenant=w.tenant AND p.subject='tenant' AND p.month=$1
		`+ledger.BudgetRuleJoin("w.tenant", "'tenant'", "$1")+`
		WHERE w.tenant=$2`, month, tenant).Scan(&tCap, &tSpent, &tReserved); err == nil && tCap.Valid && tCap.Int64 > 0 {
		used := tSpent + tReserved
		pct := (used * 100) / tCap.Int64
		if pct >= 100 && rec.NotifyQuota100 {
			title := fmt.Sprintf("【额度耗尽预警】%s 本月企业预算已达 %d%%", tenantName, pct)
			body := fmt.Sprintf("### %s\n- **月份**：%s\n- **已用/预留**：%s / %s\n- **处理入口**：%s/#admin-usage?tab=members",
				title, month, formatCNYFromMicro(used), formatCNYFromMicro(tCap.Int64), s.Config.PublicURL)
			s.dispatchTenantEventOnce(ctx, tenant, fmt.Sprintf("quota:tenant:100:%s", month), "budget.tenant.100pct", title, body, func(r notificationRecord) bool { return r.NotifyQuota100 })
		} else if pct >= 80 && rec.NotifyQuota80 {
			title := fmt.Sprintf("【额度 80%% 预警】%s 本月企业预算已使用 %d%%", tenantName, pct)
			body := fmt.Sprintf("### %s\n- **月份**：%s\n- **已用/预留**：%s / %s\n- **处理入口**：%s/#admin-usage?tab=members",
				title, month, formatCNYFromMicro(used), formatCNYFromMicro(tCap.Int64), s.Config.PublicURL)
			s.dispatchTenantEventOnce(ctx, tenant, fmt.Sprintf("quota:tenant:80:%s", month), "budget.tenant.80pct", title, body, func(r notificationRecord) bool { return r.NotifyQuota80 })
		}
	}

	// Check member monthly cap thresholds.
	rows, err := s.readDB().QueryContext(ctx, `
		SELECT m.id, m.name, `+ledger.EffectiveCap("c.cap")+`, COALESCE(p.spent,0), COALESCE(p.reserved,0)
		FROM members m
		LEFT JOIN member_caps c ON c.tenant=m.tenant AND c.member=m.id
		LEFT JOIN periods p ON p.tenant=m.tenant AND p.subject=m.id AND p.month=$1
		`+ledger.BudgetRuleJoin("m.tenant", "m.id", "$1")+`
		WHERE m.tenant=$2 AND m.active=1 AND m.role IN ('admin','dept_admin','reviewer','ops','member') AND ($3='' OR m.id=$3)`,
		month, tenant, onlyMember)
	if err != nil {
		return
	}
	type hit struct {
		id, name  string
		used, cap int64
		pct       int64
	}
	var hits []hit
	for rows.Next() {
		var mid, mname string
		var mCap sql.NullInt64
		var spent, resv int64
		if rows.Scan(&mid, &mname, &mCap, &spent, &resv) == nil && mCap.Valid && mCap.Int64 > 0 {
			used := spent + resv
			pct := (used * 100) / mCap.Int64
			if pct >= 80 {
				hits = append(hits, hit{id: mid, name: mname, used: used, cap: mCap.Int64, pct: pct})
			}
		}
	}
	rows.Close()

	for _, h := range hits {
		if h.pct >= 100 && rec.NotifyQuota100 {
			title := fmt.Sprintf("【成员额度耗尽】%s 本月额度已达 %d%%", h.name, h.pct)
			body := fmt.Sprintf("### %s\n- **成员**：%s\n- **月份**：%s\n- **已用/限额**：%s / %s\n- **调额入口**：%s/#admin-usage?tab=members",
				title, h.name, month, formatCNYFromMicro(h.used), formatCNYFromMicro(h.cap), s.Config.PublicURL)
			s.dispatchTenantEventOnce(ctx, tenant, fmt.Sprintf("quota:member:100:%s:%s", month, h.id), "budget.member.100pct", title, body, func(r notificationRecord) bool { return r.NotifyQuota100 })
		} else if h.pct >= 80 && rec.NotifyQuota80 {
			title := fmt.Sprintf("【成员额度 80%% 提醒】%s 本月额度已使用 %d%%", h.name, h.pct)
			body := fmt.Sprintf("### %s\n- **成员**：%s\n- **月份**：%s\n- **已用/限额**：%s / %s\n- **调额入口**：%s/#admin-usage?tab=members",
				title, h.name, month, formatCNYFromMicro(h.used), formatCNYFromMicro(h.cap), s.Config.PublicURL)
			s.dispatchTenantEventOnce(ctx, tenant, fmt.Sprintf("quota:member:80:%s:%s", month, h.id), "budget.member.80pct", title, body, func(r notificationRecord) bool { return r.NotifyQuota80 })
		}
	}
}

type statusCaptureWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusCaptureWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (s *Server) withBudgetRequestNotify(kind string, next AuthHandler) AuthHandler {
	return func(w http.ResponseWriter, r *http.Request, i Identity) error {
		sw := &statusCaptureWriter{ResponseWriter: w, status: http.StatusOK}
		err := next(sw, r, i)
		if err != nil || sw.status >= 300 {
			return err
		}
		ctx := r.Context()
		switch kind {
		case "created":
			var reqID, reason string
			var amountMicro int64
			var unlimited int
			if qErr := s.DB.QueryRowContext(ctx, `
				SELECT id, amount, unlimited, reason FROM budget_requests
				WHERE tenant=$1 AND member=$2 ORDER BY created DESC, id DESC LIMIT 1`,
				i.Tenant, i.Member).Scan(&reqID, &amountMicro, &unlimited, &reason); qErr == nil && reqID != "" {
				targetLabel := formatCNYFromMicro(amountMicro)
				if unlimited != 0 {
					targetLabel = "不限额"
				}
				title := fmt.Sprintf("【提额申请】%s 申请调整月度额度至 %s", i.Name, targetLabel)
				body := fmt.Sprintf("### %s\n- **申请人**：%s（%s）\n- **目标限额**：%s\n- **申请原因**：%s\n- **审批入口**：%s/#admin-members?tab=requests",
					title, i.Name, firstNonEmptyString(i.DepartmentName, "未分配部门"), targetLabel, firstNonEmptyString(reason, "—"), s.Config.PublicURL)
				s.dispatchTenantEventOnce(ctx, i.Tenant, "budget_req:created:"+reqID, "budget.request.created", title, body, func(rec notificationRecord) bool {
					return rec.NotifyBudgetRequest
				})
			}
		case "reviewed":
			reqID := r.PathValue("id")
			var memberName, state, reason string
			var amountMicro int64
			if qErr := s.DB.QueryRowContext(ctx, `
				SELECT m.name, b.state, b.amount, b.reason
				FROM budget_requests b JOIN members m ON m.id=b.member AND m.tenant=b.tenant
				WHERE b.tenant=$1 AND b.id=$2`, i.Tenant, reqID).Scan(&memberName, &state, &amountMicro, &reason); qErr == nil && (state == "approved" || state == "rejected") {
				decisionLabel := "已批准"
				if state == "rejected" {
					decisionLabel = "已拒绝"
				}
				title := fmt.Sprintf("【提额审批%s】%s 的额度申请%s", decisionLabel, memberName, decisionLabel)
				body := fmt.Sprintf("### %s\n- **申请人**：%s\n- **审批人**：%s\n- **结果**：%s\n- **原申请额度**：%s",
					title, memberName, i.Name, decisionLabel, formatCNYFromMicro(amountMicro))
				s.dispatchTenantEventOnce(ctx, i.Tenant, "budget_req:reviewed:"+reqID+":"+state, "budget.request.reviewed", title, body, func(rec notificationRecord) bool {
					return rec.NotifyBudgetRequest
				})
			}
		}
		return nil
	}
}

func firstNonEmptyString(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}
