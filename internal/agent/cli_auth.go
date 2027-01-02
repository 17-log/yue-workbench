package agent

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

var cliOpenBrowser = openBrowser
var cliPollSleep = sleepWithContext

func sleepWithContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func cleanCLIClientName(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
	runes := []rune(strings.TrimSpace(s))
	return string(runes[:min(len(runes), 80)])
}

func defaultCLIClientName() string {
	host, _ := os.Hostname()
	return cleanCLIClientName("YUE CLI · " + host)
}

func (c *cliRunner) loginPortal(a *Agent) (string, bool) {
	if portal := strings.TrimSpace(c.portal); portal != "" {
		return portal, c.allowHTTP
	}
	if _, profile := a.DiscoverOnboarding(); profile != nil && profile.PortalURL != "" {
		return profile.PortalURL, c.allowHTTP || profile.AllowHTTP
	}
	if s, err := a.LoadDirectSession(); err == nil {
		return s.PortalURL, c.allowHTTP || s.AllowHTTP
	}
	return a.State.Portal, c.allowHTTP || a.State.AllowHTTP
}

func (c *cliRunner) login(ctx context.Context, a *Agent, f commandFlags) error {
	if f.wait < 0 || f.wait > 120*time.Second {
		return errors.New("--wait 必须在 0s 到 120s 之间")
	}
	if f.resume != "" {
		return c.resumeDeviceLogin(ctx, a, f)
	}
	if f.apiKey != nil && f.scopesSet {
		return errors.New("--api-key 不能与 --scopes 同时使用")
	}
	if f.scopesSet && len(f.scopes) == 0 {
		return cliCodeError{ExitCode: 1, Code: "INVALID_SCOPE", Message: "权限参数不能为空", Hint: "权限参数无效，请运行 yue discover --json 查看可用权限。"}
	}
	portal, allowHTTP := c.loginPortal(a)
	if portal == "" {
		return errors.New("请指定 --portal <企业工作台地址>（或在同目录放置 yue-onboard.json）")
	}
	name := cmp.Or(cleanCLIClientName(f.clientName), defaultCLIClientName())
	if f.scopesSet && !f.clientNameSet {
		host, _ := os.Hostname()
		name = cleanCLIClientName("YUE CLI Scoped · " + host)
	}
	var s DirectSession
	var err error
	switch {
	case f.apiKey != nil:
		s, err = a.DirectConnectWithKey(ctx, portal, allowHTTP, *f.apiKey)
	case f.account != "" || f.password != "" || f.code != "":
		s, err = a.DirectLoginWithScopes(ctx, portal, allowHTTP, f.account, f.password, f.code, f.scopes, name)
	default:
		return c.deviceLogin(ctx, a, portal, allowHTTP, f, name)
	}
	if err != nil {
		return err
	}
	return c.loginResult(s, "")
}

const missingQuotaText = "余额 —（需 budget:read）"

func cliRemaining(s DirectSession) any {
	if !s.HasQuota {
		return nil
	}
	if s.Quota.Unlimited {
		return "不限额"
	}
	return FormatMicroCNY(s.Quota.RemainingMicroCNY)
}

func (c *cliRunner) loginResult(s DirectSession, flowID string) error {
	result := cliObject{"ok": true, "user": s.User, "tenant": s.Tenant, "portal_url": s.PortalURL,
		"gateway_url": s.GatewayURL, "key_prefix": s.KeyPrefix, "quota": s.Quota, "model": s.EffectiveModel(""),
		"minted_by": s.MintedBy, "scope_mode": s.ScopeMode, "scopes": append([]string{}, s.Scopes...), "expires_at": s.KeyExpiresAt}
	if flowID != "" {
		result["status"], result["flow_id"] = "approved", flowID
		result["next_steps"] = "yue agent setup --target <codex|claude_code|cursor> --apply --json"
	}
	if c.compact {
		result["user"], result["tenant"] = s.User.Username, s.Tenant.Name
	}
	c.result = result
	if advisory := clientVersionAdvisory(s); advisory != nil {
		result["version_advisory"] = advisory
		fmt.Fprintln(c.human, "版本提醒", advisory.Message, advisory.Hint)
	}
	quotaText := "不限额"
	if !s.HasQuota {
		result["quota"], quotaText = nil, missingQuotaText
	} else if !s.Quota.Unlimited {
		quotaText = "剩余 " + FormatMicroCNY(s.Quota.RemainingMicroCNY)
	}
	fmt.Fprintf(c.human, "登录成功：%s · %s (%s)\n", s.Tenant.Name, cmp.Or(s.User.DisplayName, s.User.Username), quotaText)
	fmt.Fprintf(c.human, "工作台：%s\n模型网关：%s\n默认模型：%s（共 %d 个可用模型，%d 个企业 MCP，%d 个企业技能）\n",
		s.PortalURL, s.GatewayURL, s.EffectiveModel(""), len(s.Models), len(s.EnabledConnectorDescriptors()), s.SkillsCount)
	return nil
}

type pendingCLILogin struct {
	FlowID          string    `json:"flow_id"`
	Portal          string    `json:"portal"`
	AllowHTTP       bool      `json:"allow_http"`
	DeviceCode      string    `json:"device_code"`
	Verifier        string    `json:"code_verifier"`
	UserCode        string    `json:"user_code"`
	VerificationURL string    `json:"verification_url"`
	ClientName      string    `json:"client_name"`
	Scopes          []string  `json:"scopes"`
	Interval        int       `json:"interval"`
	ExpiresAt       time.Time `json:"expires_at"`
}

func (a *Agent) pendingLoginFile() string { return filepath.Join(a.Dir, "pending-cli-login.json") }
func (p pendingCLILogin) nextCommand() string {
	return "yue auth login --resume " + p.FlowID + " --json"
}

func (c *cliRunner) deviceLogin(ctx context.Context, a *Agent, portal string, allowHTTP bool, f commandFlags, name string) error {
	portal, err := allowedURLWithHTTP(portal, false, allowHTTP)
	if err != nil {
		return err
	}
	verifier := protocol.Token()
	osName, arch := cliPlatform()
	request := cliObject{"client_name": name, "os": osName, "arch": arch,
		"code_challenge": protocol.Challenge(verifier), "code_challenge_method": "S256"}
	if len(f.scopes) > 0 {
		request["scopes"] = f.scopes
	}
	var auth struct {
		AuthorizationID string `json:"authorization_id"`
		DeviceCode      string `json:"device_code"`
		UserCode        string `json:"user_code"`
		VerificationURL string `json:"verification_url"`
		Interval        int    `json:"interval"`
		ExpiresIn       int    `json:"expires_in"`
	}
	const path = "/api/v1/client/device-login"
	if _, err := a.directJSONCall(ctx, portal, allowHTTP, http.MethodPost, path, "", request, &auth); err != nil {
		return err
	}
	if auth.DeviceCode == "" || auth.UserCode == "" || auth.VerificationURL == "" {
		return errors.New("工作台未返回完整的设备授权信息")
	}
	if auth.ExpiresIn <= 0 {
		auth.ExpiresIn = 600
	}
	p := pendingCLILogin{FlowID: auth.AuthorizationID, Portal: portal, AllowHTTP: allowHTTP, DeviceCode: auth.DeviceCode,
		Verifier: verifier, UserCode: auth.UserCode, VerificationURL: auth.VerificationURL, ClientName: name, Scopes: append([]string{}, f.scopes...),
		Interval: max(1, auth.Interval), ExpiresAt: time.Now().UTC().Add(time.Duration(auth.ExpiresIn) * time.Second)}
	if f.start {
		if u, err := url.Parse(p.VerificationURL); err == nil && p.FlowID == "" {
			p.FlowID = u.Query().Get("authorize")
		}
		if p.FlowID == "" {
			p.FlowID = uuid.NewString()
		}
		if strings.Trim(p.FlowID, "-_.0123456789abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ") != "" {
			return errors.New("工作台返回的登录流程编号无效")
		}
		data, err := json.Marshal(p)
		if err != nil {
			return err
		}
		if err := writeAtomic0600(a.pendingLoginFile(), data); err != nil {
			return err
		}
		out := cliObject{"ok": true, "status": "pending", "flow_id": p.FlowID, "portal_url": portal,
			"verification_url": p.VerificationURL, "user_code": p.UserCode, "expires_in": auth.ExpiresIn, "interval": p.Interval,
			"client_name": name, "scope_mode": "full"}
		out["next_command"] = c.loginContinuation(out, strings.TrimPrefix(p.nextCommand(), "yue "))
		if len(f.scopes) > 0 {
			out["scope_mode"], out["requested_scopes"] = "scoped", f.scopes
		}
		c.result = out
		fmt.Fprintf(c.human, "请打开 %s 并输入授权码 %s\n%s\n", p.VerificationURL, p.UserCode, out["next_command"])
	} else {
		fmt.Fprintf(c.Stderr, "请打开 %s 并输入授权码 %s\n", p.VerificationURL, p.UserCode)
	}
	if u := safeDownloadURL(p.VerificationURL); u != "" && !c.noBrowser && (!f.start || !c.machine()) && os.Getenv("YUE_AGENT_NO_BROWSER") != "1" {
		_ = cliOpenBrowser(u)
	}
	if f.start {
		return nil
	}
	return c.pollDeviceLogin(ctx, a, p, f)
}

var errLoginExpired = apiError{Status: 410, Code: "DEVICE_LOGIN_EXPIRED", Message: "设备授权已过期"}

func (c *cliRunner) resumeDeviceLogin(ctx context.Context, a *Agent, f commandFlags) error {
	file := a.pendingLoginFile()
	var p pendingCLILogin
	if readJSON(file, &p) != nil || p.FlowID != f.resume {
		return cliCodeError{ExitCode: 1, Code: "LOGIN_FLOW_NOT_FOUND", Message: "未找到待完成的设备登录", Hint: "请重新运行 yue auth login --start"}
	}
	if !time.Now().Before(p.ExpiresAt) {
		p.remove(file)
		return errLoginExpired
	}
	locked, err := Open(c.StateDir, c.human)
	if err != nil {
		return err
	}
	defer locked.Close()
	locked.HomeDir, locked.NoBrowser, locked.AllowHTTPDefault, locked.Prompt = a.HomeDir, a.NoBrowser, a.AllowHTTPDefault, a.Prompt
	err = c.pollDeviceLogin(ctx, locked, p, f)
	var e apiError
	if errors.As(err, &e) && (e.Code == "ACCESS_DENIED" || e.Code == "DEVICE_LOGIN_EXPIRED" || e.Code == "SCOPE_EXCEEDS_ROLE" || e.Code == "UNAUTHORIZED") {
		p.remove(file)
	}
	return err
}

// Another --start may have superseded this flow while we held agent.lock.
func (p pendingCLILogin) remove(file string) {
	var current pendingCLILogin
	if readJSON(file, &current) == nil && current.FlowID == p.FlowID && current.Verifier == p.Verifier {
		_ = os.Remove(file)
	}
}

func (c *cliRunner) pollDeviceLogin(ctx context.Context, a *Agent, p pendingCLILogin, f commandFlags) error {
	deadline := p.ExpiresAt
	resume := f.resume != ""
	if resume && f.wait > 0 && time.Until(deadline) > f.wait {
		deadline = time.Now().Add(f.wait)
	}
	waitCtx, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	poll := cliObject{"device_code": p.DeviceCode, "code_verifier": p.Verifier}
	interval := max(1, p.Interval)
	for first := true; ; first = false {
		var resp struct {
			DirectLoginResponse
			Status     string `json:"status"`
			RetryAfter int    `json:"retry_after"`
		}
		var err error
		if !first || !resume {
			err = cliPollSleep(waitCtx, time.Duration(interval)*time.Second)
		}
		if err == nil && waitCtx.Err() == nil {
			_, err = a.directJSONCall(waitCtx, p.Portal, p.AllowHTTP, http.MethodPost, "/api/v1/client/device-login/token", "", poll, &resp)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !time.Now().Before(p.ExpiresAt) {
			return errLoginExpired
		}
		var e apiError
		switch {
		case errors.As(err, &e) && e.Status == 429 && e.Code == "SLOW_DOWN":
			interval = min(30, interval+5)
		case err != nil && (waitCtx.Err() == nil || e.Code != ""):
			return err
		case resp.Status == "pending":
			if resp.RetryAfter > 0 {
				interval = resp.RetryAfter
			}
		case resp.Status == "approved":
			a.skillSyncMu.Lock()
			defer a.skillSyncMu.Unlock()
			if resume {
				p.remove(a.pendingLoginFile())
			}
			s, err := a.saveMintedSession(ctx, p.Portal, p.AllowHTTP, resp.DirectLoginResponse, "device_login")
			if err != nil {
				return err
			}
			return c.loginResult(s, f.resume)
		case waitCtx.Err() == nil:
			return errors.New("工作台返回未知的设备授权状态")
		}
		if resume && (c.once || f.wait == 0 || waitCtx.Err() != nil || !time.Now().Before(deadline)) {
			out := cliObject{"ok": true, "status": "pending", "flow_id": p.FlowID, "retry_after": interval,
				"expires_in": max(0, int(time.Until(p.ExpiresAt).Seconds()))}
			out["next_command"] = c.loginContinuation(out, strings.TrimPrefix(p.nextCommand(), "yue "))
			c.result = out
			fmt.Fprintln(c.human, "等待授权，请稍后运行", out["next_command"])
			return nil
		}
	}
}

func sessionToken(s DirectSession) cliObject {
	return cliObject{"prefix": s.KeyPrefix, "scope_mode": cmp.Or(s.ScopeMode, "full"), "scopes": append([]string{}, s.Scopes...), "expires_at": s.KeyExpiresAt}
}

func (c *cliRunner) authStatus(ctx context.Context, a *Agent) {
	s, err := a.LoadDirectSession()
	logged := err == nil && a.HasDirectSession()
	update := a.checkCLIUpdateSummary(ctx)
	out := cliObject{"ok": true, "logged_in": logged, "user": nil, "tenant": nil, "portal_url": s.PortalURL, "token": nil, "update": update}
	if logged {
		out["user"], out["tenant"], out["token"] = s.User, s.Tenant, sessionToken(s)
		fmt.Fprintln(c.human, s.Tenant.Name, cmp.Or(s.User.DisplayName, s.User.Username), s.PortalURL)
	} else {
		fmt.Fprintln(c.human, "尚未登录，请运行 yue auth login。")
	}
	if update.Available {
		fmt.Fprintln(c.human, "可升级到", update.Latest, "，运行 yue update 升级。")
	}
	c.result = out
}

func (c *cliRunner) whoami(ctx context.Context, a *Agent) error {
	s, err := a.fetchDirectBootstrap(ctx)
	if err != nil {
		return err
	}
	token := sessionToken(s)
	token["id"], token["name"], token["created_at"] = s.KeyID, s.Key.Name, s.Key.CreatedAt
	token["allowed_models"] = append([]string{}, s.Key.AllowedModels...)
	q := s.Quota
	budget := cliObject{"unlimited": q.Unlimited, "budget_micro": q.BudgetMicroCNY, "spent_micro": q.SpentMicroCNY, "remaining_micro": q.RemainingMicroCNY}
	if !s.HasQuota {
		budget = nil
	}
	c.result = cliObject{"ok": true, "user": s.User, "tenant": s.Tenant, "portal_url": s.PortalURL, "token": token, "budget": budget}
	remaining := cliRemaining(s)
	user := cmp.Or(s.User.DisplayName, s.User.Username)
	if c.compact {
		c.result = cliObject{"ok": true, "user": user, "role": s.User.Role, "department": s.User.DepartmentName,
			"tenant": s.Tenant.Name, "scopes": token["scopes"], "expires_at": s.KeyExpiresAt, "remaining": remaining}
	}
	if !s.HasQuota {
		remaining = "—（需 budget:read）"
	}
	fmt.Fprintln(c.human, s.Tenant.Name, user, s.User.DepartmentName, s.User.Role, "余额", remaining)
	fmt.Fprintln(c.human, "权限", strings.Join(s.Scopes, ", "), "到期时间", s.KeyExpiresAt)
	return nil
}

func (c *cliRunner) logout(ctx context.Context, a *Agent) error {
	s, _ := a.LoadDirectSession()
	revoked := false
	if s.MintedBy == "device_login" || s.MintedBy == "password" {
		if key, err := a.directSessionKey(s); err == nil {
			callCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			var result struct {
				Revoked bool `json:"revoked"`
			}
			_, err = a.directJSONCall(callCtx, s.PortalURL, s.AllowHTTP, http.MethodPost, "/api/v1/client/logout", key, nil, &result)
			cancel()
			revoked = err == nil && result.Revoked
			if !revoked {
				fmt.Fprintln(c.human, "未能确认服务端撤销，请在工作台检查个人密钥。")
			}
		}
	}
	if err := a.DirectLogout(); err != nil {
		return err
	}
	c.result = cliObject{"ok": true, "server_revoked": revoked}
	fmt.Fprintln(c.human, "已退出 YUE 本地助手登录。")
	return nil
}
