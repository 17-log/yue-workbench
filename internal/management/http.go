package management

import (
	"context"
	"crypto/subtle"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/17-log/yue-workbench/internal/web"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

type fault struct {
	status        int
	code, message string
}

func (e fault) Error() string { return e.code }

type detailedFault struct {
	fault
	details map[string]any
}

func (e detailedFault) Unwrap() error { return e.fault }

var (
	notFound = fault{404, "NOT_FOUND", "找不到对象或对象不可见"}
	invalid  = fault{400, "INVALID_REQUEST", "请检查提交内容"}
	denied   = fault{403, "FORBIDDEN", "当前身份无权执行此操作"}
	unauth   = fault{401, "UNAUTHORIZED", "请重新登录或检查设备凭证"}
	conflict = fault{409, "STATE_CONFLICT", "状态已变化，请刷新后重试"}
)

type Handler func(http.ResponseWriter, *http.Request) error
type AuthHandler func(http.ResponseWriter, *http.Request, Identity) error

func (s *Server) Handler() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /metrics", wrap(s.prometheusMetrics))
	m.HandleFunc("GET /api/v1/ops/metrics", wrap(s.prometheusMetrics))
	health := func(w http.ResponseWriter, r *http.Request) {
		respond(w, http.StatusOK, map[string]string{"status": "ok"})
	}
	m.HandleFunc("GET /health", health)
	m.HandleFunc("GET /healthz", health)
	m.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if s.DB == nil || s.DB.PingContext(ctx) != nil || (s.ReadDB != nil && s.ReadDB != s.DB && s.ReadDB.PingContext(ctx) != nil) {
			respond(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable"})
			return
		}
		respond(w, http.StatusOK, map[string]string{"status": "ready"})
	})
	if s.Config.Mode != "gateway" {
		m.HandleFunc("GET "+protocol.PortalHealthPath, s.serviceHealth(protocol.PortalService, true))
		var publicDownloads web.Downloads
		if s.Config.Demo || s.Config.SelfHosted {
			publicDownloads = s.downloads
		}
		enable := newRateGate(s.Config.TrustProxy)
		m.HandleFunc("GET /cli-install.md", wrap(enable.limit("cli-public", 120, s.cliInstall)))
		m.HandleFunc("GET /cli-guide.md", wrap(enable.limit("cli-public", 120, cliGuide)))
		m.HandleFunc("GET /downloads/cli/SHA256SUMS.txt", wrap(enable.limit("cli-download", 30, s.cliChecksums)))
		m.HandleFunc("GET /downloads/cli/{asset}", wrap(enable.limit("cli-download", 30, s.publicCLIDownload)))
		m.Handle("GET /", web.Handler(publicDownloads))
		m.HandleFunc("GET /auth/config", s.authConfig)
		m.HandleFunc("GET /api/v1/auth-options", s.authConfig)
		if s.oidc != nil {
			m.HandleFunc("POST /auth/oidc/start", wrap(enable.limit("login", 12, s.startOIDC)))
			m.HandleFunc("GET /auth/oidc/callback", wrap(oidcBrowserCallback(enable.limit("oidc-callback", 24, s.oidcCallback))))
			m.HandleFunc("GET /auth/oidc/tenants", wrap(s.listTenantChoices))
			m.HandleFunc("POST /auth/oidc/tenants", wrap(s.chooseTenant))
		} else {
			m.HandleFunc("POST /preview/login", wrap(enable.limit("login", 12, s.login)))
			m.HandleFunc("POST /api/v1/session", wrap(enable.limit("login", 12, s.login)))
			m.HandleFunc("POST /preview/accept-invite", wrap(enable.limit("login", 12, s.acceptInvite)))
			m.HandleFunc("POST /api/v1/accept-invite", wrap(enable.limit("login", 12, s.acceptInvite)))
			m.HandleFunc("POST /preview/invites", s.portal(s.invite))
		}
		m.HandleFunc("POST /preview/logout", s.portal(s.logout))
		m.HandleFunc("DELETE /api/v1/session", s.portal(s.logout))
		m.HandleFunc("GET /api/v1/me", s.portal(s.meProfile))
		m.HandleFunc("GET /api/v1/me/onboarding-status", s.portal(s.myOnboardingStatus))
		m.HandleFunc("GET /api/v1/me/api-keys", s.portal(s.listMyAPIKeys))
		m.HandleFunc("POST /api/v1/me/api-keys", s.portal(s.createMyAPIKey))
		m.HandleFunc("DELETE /api/v1/me/api-keys/{id}", s.portal(s.revokeMyAPIKey))
		for _, route := range clientRoutes {
			m.HandleFunc(route.Method+" "+route.Path, route.Handler(s, enable, route.Scope))
		}
		m.HandleFunc("GET /api/v1/client-setup", s.portal(s.clientSetup))
		m.HandleFunc("GET /api/v1/me/client-setup", s.portal(s.clientSetup))
		m.HandleFunc("POST /api/v1/me/client-setup", s.portal(s.clientSetupPost))
		m.HandleFunc("GET /api/v1/me/mcp-config", s.portal(s.myMCPConfig))
		m.HandleFunc("GET /api/v1/me/device-limit", s.portal(s.ownDeviceQuota))
		m.HandleFunc("POST /api/v1/me/switch-tenant", s.portal(s.switchTenant))
		m.HandleFunc("POST /internal/v1/usage-events", wrap(s.receiveUsageEvent))
		if s.Caps().EnablePlatformAPI {
			m.HandleFunc("GET /api/v1/platform/billing-route", s.portal(s.currentBillingRoute))
			m.HandleFunc("GET /api/v1/platform/billing-route/incidents", s.portal(s.openBillingRouteIncidents))
			m.HandleFunc("POST /api/v1/platform/billing-route/revalidate", s.portal(s.reviewBillingRoute))
		}
		m.HandleFunc("POST /api/v1/tenant/route-pauses/{model}/release", s.portal(s.unpauseTenantRoute))
		m.HandleFunc("GET /api/v1/tenant/billing-reviews", s.portal(s.billingReviewQueue))
		m.HandleFunc("POST /api/v1/tenant/billing-reviews/{id}/resolve", s.portal(s.resolveBillingReview))
		m.HandleFunc("POST /api/v1/tenant/billing-reviews/release-all", s.portal(s.releaseAllBillingReviews))
		if s.Caps().EnablePlatformAPI {
			m.HandleFunc("GET /api/v1/platform/prices", s.portal(s.listPriceVersions))
			m.HandleFunc("POST /api/v1/platform/prices", s.portal(s.newPriceVersion))
			m.HandleFunc("GET /api/v1/platform/tenants", s.portal(s.listPlatformTenants))
			m.HandleFunc("POST /api/v1/platform/tenants", s.portal(s.createPlatformTenant))
			m.HandleFunc("GET /api/v1/platform/tenants/{id}/settings", s.portal(s.tenantServiceSettings))
			m.HandleFunc("PATCH /api/v1/platform/tenants/{id}/settings", s.portal(s.updateTenantServiceSettings))
			m.HandleFunc("PATCH /api/v1/platform/tenants/{id}", s.portal(s.updatePlatformTenant))
			m.HandleFunc("GET /api/v1/platform/tenants/{id}/initial-invitation", s.portal(s.platformInitialInvitation))
			m.HandleFunc("GET /api/v1/platform/artifacts", s.portal(s.listArtifacts))
			m.HandleFunc("POST /api/v1/platform/artifacts", s.portal(s.createArtifact))
			m.HandleFunc("GET /api/v1/platform/artifacts/{id}", s.portal(s.getArtifact))
			m.HandleFunc("POST /api/v1/platform/artifacts/{id}/upload-session", s.portal(s.renewArtifactUpload))
			m.HandleFunc("POST /api/v1/platform/artifacts/{id}/approve", s.portal(s.approveArtifact))
			m.HandleFunc("POST /api/v1/platform/artifacts/{id}/revoke", s.portal(s.revokeArtifact))
		}
		m.HandleFunc("PUT /artifact-upload/{tenant}/{id}", wrap(s.uploadArtifact))
		m.HandleFunc("GET /api/v1/uploads/{id}", s.portal(s.uploadStatus))
		m.HandleFunc("POST /api/v1/uploads/{id}/complete", s.portal(s.completeArtifactUpload))
		if s.Caps().EnablePlatformAPI {
			m.HandleFunc("GET /api/v1/platform/releases", s.portal(s.listReleases))
			m.HandleFunc("POST /api/v1/platform/releases", s.portal(s.createRelease))
			m.HandleFunc("POST /api/v1/platform/releases/preview", s.portal(s.previewRelease))
			m.HandleFunc("GET /api/v1/platform/releases/{id}", s.portal(s.getRelease))
			m.HandleFunc("GET /api/v1/platform/releases/{id}/targets", s.portal(s.checkReleaseTargets))
			m.HandleFunc("POST /api/v1/platform/releases/{id}/revoke", s.portal(s.revokeRelease))
			m.HandleFunc("GET /api/v1/platform/rollouts", s.portal(s.listRollouts))
			m.HandleFunc("POST /api/v1/platform/rollouts", s.portal(s.createRollout))
			m.HandleFunc("GET /api/v1/platform/rollouts/{id}", s.portal(s.getRollout))
			m.HandleFunc("POST /api/v1/platform/rollouts/{id}/advance", s.portal(s.advanceRollout))
			m.HandleFunc("POST /api/v1/platform/rollouts/{id}/pilot-export", s.portal(s.exportPilotEvidence))
			m.HandleFunc("POST /api/v1/platform/rollouts/{id}/pause", s.portal(s.rolloutState(false)))
			m.HandleFunc("POST /api/v1/platform/rollouts/{id}/resume", s.portal(s.rolloutState(true)))
			m.HandleFunc("POST /api/v1/platform/rollouts/{id}/devices/{device}/retry", s.portal(s.retryRolloutDevice))
			m.HandleFunc("GET /api/v1/platform/rollouts/{id}/incidents", s.portal(s.rolloutIncidents))
			m.HandleFunc("POST /api/v1/platform/rollouts/{id}/incidents", s.portal(s.reportRolloutIncident))
			m.HandleFunc("POST /api/v1/platform/releases/{id}/rollback", s.portal(s.rollbackRelease))
		}
		m.HandleFunc("GET /api/v1/tasks/{id}/release-plan", s.device(s.releasePlan))
		m.HandleFunc("POST /api/v1/artifacts/{id}/download-ticket", s.device(s.artifactTicket))
		m.HandleFunc("GET /artifact-download/{ticket}/{part}", s.device(s.downloadArtifact))
		m.HandleFunc("GET /api/v1/support/failures", s.portal(s.supportFailures))
		m.HandleFunc("GET /api/v1/support/operators", s.portal(s.supportOperators))
		m.HandleFunc("GET /api/v1/support/cases", s.portal(s.listSupportCases))
		m.HandleFunc("POST /api/v1/support/cases", s.portal(s.openSupportCase))
		m.HandleFunc("GET /api/v1/support/cases/{id}", s.portal(s.getSupportCase))
		m.HandleFunc("GET /api/v1/support/cases/{id}/audit-events", s.portal(s.supportAuditEvents))
		m.HandleFunc("POST /api/v1/support/cases/{id}/grant", s.portal(s.supportGrant(false)))
		m.HandleFunc("POST /api/v1/support/cases/{id}/revoke-grant", s.portal(s.supportGrant(true)))
		m.HandleFunc("POST /api/v1/support/cases/{id}/collect", s.portal(s.supportTasks("collect_diagnostics")))
		m.HandleFunc("POST /api/v1/support/cases/{id}/verify", s.portal(s.supportTasks("validate_sample")))
		m.HandleFunc("GET /api/v1/support/cases/{id}/diagnostics", s.portal(s.listDiagnostics))
		m.HandleFunc("DELETE /api/v1/support/cases/{id}/diagnostics/{package}", s.portal(s.deleteDiagnostic))
		m.HandleFunc("POST /api/v1/support/cases/{id}/diagnostics/{package}/download-ticket", s.portal(s.supportTicket))
		m.HandleFunc("GET /support-download/{id}", s.portal(s.supportDownload))
		m.HandleFunc("POST /api/v1/tasks/{id}/diagnostics", s.device(s.submitDiagnostic))
		m.HandleFunc("GET /api/v1/tasks/{id}/diagnostics", s.device(s.diagnosticContext))
		m.HandleFunc("GET /api/v1/models", s.portalOrDevice(s.modelCatalog, s.modelCatalog))
		m.HandleFunc("GET /api/v1/tenant/model-catalog", s.portal(s.tenantModelCatalog))
		if s.Caps().EnablePlatformAPI {
			m.HandleFunc("GET /api/v1/platform/model-catalog", s.portal(s.platformModelCatalog))
			m.HandleFunc("GET /api/v1/platform/tenants/{tenant}/model-grants", s.portal(s.modelGrant))
			m.HandleFunc("PATCH /api/v1/platform/tenants/{tenant}/model-grants", s.portal(s.updateModelGrant))
		}
		m.HandleFunc("GET /api/v1/tenant/model-grants", s.portal(s.modelGrant))
		m.HandleFunc("PATCH /api/v1/tenant/model-grants", s.portal(s.updateModelGrant))
		m.HandleFunc("GET /api/v1/tenant/model-channels", s.portal(s.listModelChannels))
		m.HandleFunc("POST /api/v1/tenant/model-channels", s.portal(s.createModelChannel))
		m.HandleFunc("GET /api/v1/tenant/model-channels/catalog", s.portal(s.modelPricingCatalog))
		m.HandleFunc("POST /api/v1/tenant/model-channels/probe", s.portal(s.probeModelChannel))
		m.HandleFunc("POST /api/v1/tenant/model-channels/discover", s.portal(s.discoverModelChannel))
		m.HandleFunc("POST /api/v1/tenant/model-channels/batch", s.portal(s.batchCreateModelChannels))
		m.HandleFunc("PATCH /api/v1/tenant/model-channels/{id}", s.portal(s.updateModelChannel))
		m.HandleFunc("DELETE /api/v1/tenant/model-channels/{id}", s.portal(s.deleteModelChannel))
		m.HandleFunc("POST /api/v1/tenant/model-channels/{id}/test", s.portal(s.testModelChannel))
		m.HandleFunc("GET /api/v1/tenant/model-providers", s.portal(s.listModelProviders))
		m.HandleFunc("POST /api/v1/tenant/model-providers", s.portal(s.createModelProvider))
		m.HandleFunc("PATCH /api/v1/tenant/model-providers/{id}", s.portal(s.updateModelProvider))
		m.HandleFunc("DELETE /api/v1/tenant/model-providers/{id}", s.portal(s.deleteModelProvider))
		m.HandleFunc("POST /api/v1/tenant/model-providers/{id}/sync-models", s.portal(s.syncModelProviderModels))
		m.HandleFunc("GET /api/v1/tenant/guardrails", s.portal(s.getTenantGuardrails))
		m.HandleFunc("PUT /api/v1/tenant/guardrails", s.portal(s.updateTenantGuardrails))
		m.HandleFunc("GET /api/v1/ops/channels/status", s.portal(s.opsChannelsStatus))
		m.HandleFunc("GET /api/v1/ops/events", s.portal(s.opsEvents))
		m.HandleFunc("POST /api/v1/ops/channels/{id}/reset-cooldown", s.portal(s.opsResetCooldown))
		m.HandleFunc("POST /api/v1/ops/channels/{id}/drain", s.portal(s.opsDrainChannel))
		m.HandleFunc("GET /api/v1/tenant/members/{id}/model-grants", s.portal(s.modelGrant))
		m.HandleFunc("PATCH /api/v1/tenant/members/{id}/model-grants", s.portal(s.updateModelGrant))

		m.HandleFunc("POST /api/v1/device-authorizations", wrap(enable.limit("device", 45, s.beginDevice)))
		m.HandleFunc("GET /api/v1/connectors", s.portalOrDevice(s.listConnectors, s.listConnectors))
		m.HandleFunc("POST /api/v1/tenant/connectors", s.portal(s.createConnector))
		m.HandleFunc("PATCH /api/v1/tenant/connectors/{id}", s.portal(s.updateConnector))
		m.HandleFunc("DELETE /api/v1/tenant/connectors/{id}", s.portal(s.deleteConnector))
		m.HandleFunc("POST /api/v1/tenant/connectors/{id}/test", s.portal(s.testConnector))
		m.HandleFunc("GET /api/v1/onboarding-config", s.portal(s.onboardingConfig))
		m.HandleFunc("GET /api/v1/deployment-bundles/{target}", s.portal(s.deploymentBundle))
		m.HandleFunc("GET /api/v1/deployment-options", s.portal(s.deploymentOptionsWithLinux))
		m.HandleFunc("GET /api/v1/data-processing", s.portal(s.dataProcessing))
		m.HandleFunc("POST /api/v1/deployment-attempts", s.portal(s.startDeployment))
		m.HandleFunc("GET /api/v1/deployment-attempts/{id}", s.portal(s.getDeploymentAttempt))
		m.HandleFunc("GET /deployment-download/{id}", s.portal(s.deploymentDownload))
		m.HandleFunc("POST /api/v1/deployment-precheck", wrap(enable.limit("deployment-precheck", 45, s.recordDeploymentPrecheck)))
		m.HandleFunc("GET /api/v1/tenant/deployment-funnel", s.portal(s.deploymentStatistics))
		m.HandleFunc("POST /api/v1/tenant/deployment-funnel/{id}/assistance", s.portal(s.deploymentAssistance))
		m.HandleFunc("GET /api/v1/device-authorizations/{id}", s.portal(s.viewDeviceAuth))
		m.HandleFunc("POST /api/v1/device-authorizations/confirm", s.portal(s.confirmDevice))
		m.HandleFunc("POST /api/v1/device-authorizations/token", wrap(enable.limit("poll", 120, s.pollDevice)))
		m.HandleFunc("GET /api/v1/devices/{id}", s.portal(s.getDevice))
		m.HandleFunc("GET /api/v1/devices/{id}/deployer-upgrade", s.portal(s.deviceUpgrade))
		m.HandleFunc("GET /api/v1/devices/{id}/deployer-upgrade/{package}", s.portal(s.deviceUpgrade))
		m.HandleFunc("GET /api/v1/devices/{id}/sample-usage", s.portal(s.observedSampleUsage))
		m.HandleFunc("GET /api/v1/devices/{id}/desktop-evidence", s.portal(s.deviceDesktopEvidence))
		m.HandleFunc("PUT /api/v1/devices/{id}/desktop-evidence/{run}", s.device(s.submitDesktopEvidence))
		m.HandleFunc("GET /api/v1/tenant/desktop-evidence", s.portal(s.tenantDesktopEvidence))
		m.HandleFunc("POST /api/v1/tenant/desktop-evidence/{id}/review", s.portal(s.reviewDesktopEvidence))
		m.HandleFunc("GET /api/v1/devices", s.portal(s.listDevices))
		m.HandleFunc("GET /api/v1/devices/{id}/installations", s.portal(s.deviceInstallations))
		m.HandleFunc("POST /api/v1/devices/{id}/installations/{skill}/manual-discovery", s.portal(s.confirmSkillDiscovery))
		m.HandleFunc("GET /api/v1/devices/{id}/skill-operations", s.portal(s.skillOperations))
		m.HandleFunc("POST /api/v1/devices/{id}/revoke", s.portal(s.revokeDevice))
		m.HandleFunc("POST /api/v1/devices/{id}/unlink", wrap(s.unlinkDevice))
		m.HandleFunc("POST /api/v1/devices/{id}/heartbeat", s.device(s.heartbeat))
		m.HandleFunc("POST /api/v1/devices/{id}/inventory", s.device(s.reportInventory))
		m.HandleFunc("GET /api/v1/devices/{id}/policy", s.device(s.policy))
		m.HandleFunc("GET /api/v1/devices/{id}/runtime-policy", s.device(s.runtimePolicy))
		m.HandleFunc("POST /api/v1/devices/{id}/model-credentials", s.device(s.issueModel))
		m.HandleFunc("POST /api/v1/devices/{id}/tasks", s.portal(s.createTask))
		m.HandleFunc("GET /api/v1/devices/{id}/tasks", s.portalOrDevice(s.listTasks, s.listTasks))
		m.HandleFunc("GET /api/v1/devices/{id}/task-options", s.portal(s.taskOptions))
		m.HandleFunc("POST /api/v1/devices/{id}/tasks/lease", s.device(s.leaseTask))
		m.HandleFunc("POST /api/v1/tasks/{id}/renew", s.device(s.renewTask))
		m.HandleFunc("GET /api/v1/tasks/{id}/events", s.portalOrDevice(s.taskEvents, s.taskEvents))
		m.HandleFunc("POST /api/v1/tasks/{id}/events", s.device(s.taskEvent))
		m.HandleFunc("GET /api/v1/tasks/{id}", s.portalOrDevice(s.taskDetail, s.taskDetail))
		m.HandleFunc("POST /api/v1/tasks/{id}/cancel", s.portal(s.cancelTask))
		m.HandleFunc("POST /api/v1/skills", s.portal(s.createCatalogSkill))
		m.HandleFunc("GET /api/v1/skills/{id}", s.portal(s.getCatalogSkill))
		m.HandleFunc("PATCH /api/v1/skills/{id}", s.portal(s.updateCatalogSkill))
		m.HandleFunc("POST /api/v1/skills/{id}/versions", s.portal(s.createCatalogVersionEntry))
		m.HandleFunc("GET /api/v1/skill-versions/{id}", s.portal(s.getCatalogVersion))
		m.HandleFunc("POST /api/v1/uploads/{id}/renew", s.portal(s.renewSkillUpload))
		m.HandleFunc("PUT /skill-upload/{tenant}/{id}", wrap(s.putSkillArchiveEntry))
		m.HandleFunc("GET /api/v1/skills", s.portalOrDevice(s.skills, s.skills))
		m.HandleFunc("POST /api/v1/skills/quick-publish", s.portal(s.quickPublishSkill))
		m.HandleFunc("POST /api/v1/skills/import-git", s.portal(s.importSkillsFromGit))
		m.HandleFunc("GET /api/v1/me/default-skills", s.portal(s.myDefaultSkills))
		m.HandleFunc("GET /api/v1/me/installed-skills", s.portal(s.myInstalledSkills))
		m.HandleFunc("GET /api/v1/tenant/skill-policy", s.portal(s.getTenantSkillPolicy))
		m.HandleFunc("PATCH /api/v1/tenant/skill-policy", s.portal(s.updateTenantSkillPolicy))
		m.HandleFunc("GET /api/v1/tenant/default-skills", s.portal(s.defaultSkillSettings))
		m.HandleFunc("PATCH /api/v1/tenant/default-skills", s.portal(s.updateDefaultSkills))
		m.HandleFunc("PUT /api/v1/tenant/default-skills/{slug}", s.portal(s.setTenantDefaultSkillBySlug))
		m.HandleFunc("DELETE /api/v1/tenant/default-skills/{slug}", s.portal(s.removeTenantDefaultSkillBySlug))
		m.HandleFunc("GET /api/v1/tenant/default-skill-options", s.portal(s.defaultSkillOptions))
		m.HandleFunc("GET /api/v1/skills/{id}/versions", s.portal(s.skillVersions))
		m.HandleFunc("GET /preview/drafts", s.portal(s.drafts))
		m.HandleFunc("GET /preview/catalog/skills", s.portal(s.ownedCatalogSkills))
		m.HandleFunc("GET /preview/drafts/{id}", s.portal(s.reviewContent))
		m.HandleFunc("POST /preview/drafts", s.portal(s.newDraft))
		for _, action := range []string{"submit", "review", "publish", "revoke"} {
			m.HandleFunc("POST /api/v1/skill-versions/{id}/"+action, s.portal(s.skillTransition(action)))
		}
		m.HandleFunc("GET /api/v1/skills/{id}/readme", s.portal(s.skillReadme))
		m.HandleFunc("GET /api/v1/skills/{id}/bundle.zip", s.portalOrDevice(s.downloadSkillBundleZip, s.downloadSkillBundleZip))
		m.HandleFunc("GET /api/v1/skill-versions/{id}/guide", s.portal(s.skillGuide))
		m.HandleFunc("GET /api/v1/skill-versions/{id}/bundle.zip", s.portalOrDevice(s.downloadSkillBundleZip, s.downloadSkillBundleZip))
		m.HandleFunc("POST /api/v1/skill-versions/{id}/activity", s.portal(s.portalSkillActivity))
		m.HandleFunc("GET /api/v1/tenant/skills/roi", s.portal(s.skillROI))
		m.HandleFunc("GET /api/v1/tenant/skill-activity", s.portal(s.skillStatistics))
		m.HandleFunc("GET /api/v1/tenant/skill-activity/export", s.portal(s.exportSkillStatistics))
		m.HandleFunc("POST /api/v1/skill-versions/{id}/download-ticket", s.portalOrDevice(s.skillExportTicket, s.skillInstallTicket))
		m.HandleFunc("GET /skill-download/{id}/{part}", s.portalOrDevice(s.skillDownload("export"), s.skillDownload("install")))
		if s.Config.Demo || s.Config.SelfHosted {
			m.HandleFunc("GET /preview/device-skills/{id}", s.device(s.downloadSkill))
		}
		m.HandleFunc("POST /api/v1/devices/{id}/skill-activation-check", s.device(s.activationCheck))
		m.HandleFunc("GET /api/v1/me/budget", s.portal(s.myBudget))
		m.HandleFunc("GET /api/v1/tenant/wallet", s.portal(s.wallet))
		m.HandleFunc("POST /api/v1/tenant/wallet/self-hosted-credit", s.portal(s.selfHostedCredit))
		m.HandleFunc("GET /api/v1/tenant/wallet/reconciliation", s.portal(s.walletReconciliation))
		m.HandleFunc("POST /api/v1/tenant/wallet/reconciliation/resume", s.portal(s.resumeWalletCharging))
		m.HandleFunc("GET /api/v1/tenant/wallet-entries", s.portal(s.walletEntries))
		m.HandleFunc("GET /api/v1/tenant/topups", s.portal(s.listTopups))
		m.HandleFunc("POST /api/v1/tenant/topups", s.portal(s.newTopup))
		if s.Caps().EnablePlatformAPI {
			m.HandleFunc("POST /api/v1/platform/topups/{id}/confirm", s.portal(s.confirmTopup))
			m.HandleFunc("POST /api/v1/platform/adjustments", s.portal(s.adjustment))
		}

		m.HandleFunc("GET /api/v1/usage/analytics", s.portal(s.myUsageAnalytics))
		m.HandleFunc("GET /api/v1/tenant/usage/analytics", s.portal(s.usageAnalytics))
		m.HandleFunc("GET /api/v1/tenant/usage/summary", s.portal(s.usageSummary))
		m.HandleFunc("GET /api/v1/tenant/usage", s.portal(s.usage))
		m.HandleFunc("GET /api/v1/tenant/usage/options", s.portal(s.usageOptions))
		m.HandleFunc("GET /api/v1/tenant/usage/export.csv", s.portal(s.exportUsageChargebackCSV))
		m.HandleFunc("GET /api/v1/tenant/onboarding-status", s.portal(s.tenantOnboardingStatus))
		m.HandleFunc("GET /api/v1/usage/{id}", s.portal(s.usageStatement))
		m.HandleFunc("GET /api/v1/tenant/usage/{id}", s.portal(s.usageStatement))
		m.HandleFunc("GET /api/v1/tenant/monthly-bills/{month}", s.portal(s.monthlyBill))
		m.HandleFunc("POST /api/v1/tenant/monthly-bills/{month}/versions", s.portal(s.publishMonthlyBill))
		m.HandleFunc("GET /api/v1/tenant/monthly-bills/{month}/versions/{version}", s.portal(s.monthlyBillVersion))
		m.HandleFunc("GET /api/v1/tenant/monthly-bills/{month}/versions/{version}/download", s.portal(s.monthlyBillDownload))
		m.HandleFunc("GET /api/v1/tenant/budget", s.portal(s.budgetSnapshot))
		m.HandleFunc("PATCH /api/v1/tenant/budget", s.portal(s.updateBudget))
		m.HandleFunc("POST /api/v1/tenant/budget/reallocate", s.portal(s.reallocateBudget))
		m.HandleFunc("GET /api/v1/tenant/member-default-budget", s.portal(s.memberDefaultBudget))
		m.HandleFunc("PATCH /api/v1/tenant/member-default-budget", s.portal(s.updateMemberDefaultBudget))
		m.HandleFunc("GET /api/v1/tenant/members/{id}/budget", s.portal(s.budgetSnapshot))
		m.HandleFunc("PATCH /api/v1/tenant/members/{id}/budget", s.portal(s.updateBudget))
		m.HandleFunc("GET /api/v1/tenant/budget-requests", s.portal(s.budgetRequests))
		m.HandleFunc("POST /api/v1/tenant/budget-requests", s.portal(s.withBudgetRequestNotify("created", s.newBudgetRequest)))
		m.HandleFunc("POST /api/v1/tenant/budget-requests/{id}/review", s.portal(s.withBudgetRequestNotify("reviewed", s.reviewBudget)))
		m.HandleFunc("GET /api/v1/budget-requests", s.portal(s.budgetRequests))
		m.HandleFunc("POST /api/v1/budget-requests", s.portal(s.withBudgetRequestNotify("created", s.newBudgetRequest)))
		m.HandleFunc("POST /api/v1/budget-requests/{id}/review", s.portal(s.withBudgetRequestNotify("reviewed", s.reviewBudget)))
		m.HandleFunc("GET /api/v1/tenant/notifications", s.portal(s.getNotificationSettings))
		m.HandleFunc("PATCH /api/v1/tenant/notifications", s.portal(s.updateNotificationSettings))
		m.HandleFunc("POST /api/v1/tenant/notifications/test", s.portal(s.testNotificationSettings))
		m.HandleFunc("GET /api/v1/tenant/members", s.portal(s.members))
		m.HandleFunc("GET /api/v1/tenant/member-directory", s.portal(s.memberDirectory))
		m.HandleFunc("GET /api/v1/tenant/organization", s.portal(s.organizationSettings))
		m.HandleFunc("PATCH /api/v1/tenant/organization", s.portal(s.editOrganizationSettings))
		m.HandleFunc("GET /api/v1/tenant/organization/login", s.portal(s.organizationLogin))
		m.HandleFunc("POST /api/v1/tenant/members/invitations", s.portal(s.inviteEmail))
		m.HandleFunc("GET /api/v1/tenant/members/invitations/{id}/link", s.portal(s.invitationLink))
		m.HandleFunc("GET /api/v1/tenant/members/import-template.csv", s.portal(s.importTemplateCSV))
		m.HandleFunc("GET /api/v1/tenant/members/invitations-export.csv", s.portal(s.exportPendingInvitationsCSV))
		m.HandleFunc("POST /api/v1/tenant/members/import-previews", s.portal(s.previewMembers))
		m.HandleFunc("POST /preview/tenant/member-import-csv", s.portal(s.previewCSV))
		m.HandleFunc("GET /preview/tenant/invitations", s.portal(s.pendingInvitations))
		m.HandleFunc("POST /api/v1/tenant/members/imports", s.portal(s.commitMembers))
		m.HandleFunc("GET /api/v1/tenant/members/{id}", s.portal(s.getMember))
		m.HandleFunc("GET /api/v1/tenant/members/{id}/device-limit", s.portal(s.memberDeviceLimit))
		m.HandleFunc("PATCH /api/v1/tenant/members/{id}/device-limit", s.portal(s.updateMemberDeviceLimit))
		m.HandleFunc("PATCH /api/v1/tenant/members/{id}", s.portal(s.updateMember))
		m.HandleFunc("GET /api/v1/tenant/departments", s.portal(s.departments))
		m.HandleFunc("POST /api/v1/tenant/departments", s.portal(s.newDepartment))
		m.HandleFunc("PATCH /api/v1/tenant/departments/{id}", s.portal(s.renameDepartment))
		m.HandleFunc("DELETE /api/v1/tenant/departments/{id}", s.portal(s.deleteDepartment))
		m.HandleFunc("GET /api/v1/tenant/departments/{id}/model-grants", s.portal(s.departmentModelGrant))
		m.HandleFunc("PATCH /api/v1/tenant/departments/{id}/model-grants", s.portal(s.updateDepartmentModelGrant))
		m.HandleFunc("GET /api/v1/tenant/audit-events", s.portal(s.auditEvents))
		m.HandleFunc("GET /api/v1/tenant/exports", s.portal(s.listExports))
		m.HandleFunc("POST /api/v1/tenant/exports", s.portal(s.createExport))
		m.HandleFunc("GET /api/v1/tenant/exports/{id}", s.portal(s.getExport))
		m.HandleFunc("GET /tenant-export/{id}", s.portal(s.downloadExport))
	}
	var routes http.Handler = m
	if s.Config.Mode != "management" {
		mcp := http.NewServeMux()
		mcp.HandleFunc("/gateway/mcp/{slug}", s.gatewayMCPProxy)
		mcp.HandleFunc("/gateway/mcp/{slug}/{rest...}", s.gatewayMCPProxy)
		routes = routeMCPProxy(mcp, m)
		m.HandleFunc("GET /gateway/v1/health", func(w http.ResponseWriter, r *http.Request) {
			s.serviceHealth(protocol.GatewayService, s.hasConfiguredModels(r.Context()))(w, r)
		})
		m.HandleFunc("GET /gateway/v1/sample-runs/{run}/usage", s.device(s.sampleUsageReceipt))
		m.HandleFunc("PUT /gateway/v1/desktop-samples/{run}", s.device(s.registerDesktopSample))
		m.HandleFunc("GET /gateway/v1/desktop-samples/{run}/usage", s.device(s.desktopSampleUsageReceipt))
		m.HandleFunc("POST /gateway/v1/responses", s.gateway)
		m.HandleFunc("POST /v1/responses", s.gateway)
		m.HandleFunc("POST /gateway/v1/chat/completions", s.gatewayChatCompletions)
		m.HandleFunc("POST /v1/chat/completions", s.gatewayChatCompletions)
		m.HandleFunc("POST /gateway/v1/messages", s.gatewayAnthropicMessages)
		m.HandleFunc("POST /v1/messages", s.gatewayAnthropicMessages)
		m.HandleFunc("POST /gateway/v1/messages/count_tokens", s.gatewayAnthropicCountTokens)
		m.HandleFunc("POST /v1/messages/count_tokens", s.gatewayAnthropicCountTokens)
		m.HandleFunc("GET /gateway/v1/models", s.gatewayModelsV2)
		m.HandleFunc("GET /v1/models", s.gatewayModelsV2)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("Referrer-Policy", "no-referrer")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data:; connect-src 'self' http://127.0.0.1:18789 http://localhost:18789; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Request-Id", uuid.NewString())
		// Reject nested paths before ServeMux can redirect a traversal to another route.
		if name, ok := strings.CutPrefix(r.URL.Path, "/downloads/cli/"); ok && !validDownloadName(name) {
			http.NotFound(w, r)
			return
		}
		routes.ServeHTTP(w, r)
	})
}

func (s *Server) serviceHealth(service string, configured bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
		defer cancel()
		if !configured || s.DB.PingContext(ctx) != nil ||
			(service == protocol.GatewayService && s.requireBillingStorage(ctx, s.DB) != nil) {
			respond(w, http.StatusServiceUnavailable, protocol.EndpointHealth{Service: service, Status: "unavailable", Time: protocol.WireTime(time.Now())})
			return
		}
		respond(w, http.StatusOK, protocol.EndpointHealth{Service: service, Status: "ready", Time: protocol.WireTime(time.Now())})
	}
}
func wrap(fn Handler) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if err := fn(w, r); err != nil {
			writeError(w, err)
		}
	}
}

var (
	logURLCredentials = regexp.MustCompile(`://[^\s/?#@]+@`)
	logToken          = regexp.MustCompile(`(?i)(?:bearer\s+|yue_sk_|sk-|AIza)[^\s,;"'&]+`)
	logSecret         = regexp.MustCompile(`(?i)((?:password|secret|token|api_key|key|sign)["']?\s*[=:]\s*)(?:"[^"]*"|'[^']*'|[^\s&;,]+)`)
)

func sanitizeErrorForLog(err error) string {
	if err == nil {
		return ""
	}
	msg := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return ' '
		}
		return r
	}, err.Error())
	msg = logURLCredentials.ReplaceAllString(msg, "://[REDACTED]@")
	msg = logToken.ReplaceAllString(msg, "[REDACTED]")
	msg = logSecret.ReplaceAllString(msg, "$1[REDACTED]")
	n := 0
	for i := range msg {
		if n == 300 {
			return msg[:i]
		}
		n++
	}
	return msg
}

func writeError(w http.ResponseWriter, err error) {
	var df detailedFault
	var e fault
	details := map[string]any{}
	switch {
	case errors.As(err, &df):
		e = df.fault
		if df.details != nil {
			details = df.details
		}
	case errors.As(err, &e):
	case errors.Is(err, sql.ErrNoRows):
		e = notFound
	default:
		slog.Error("operation failed", "trace", w.Header().Get("X-Request-Id"), "type", fmt.Sprintf("%T", err), "error", sanitizeErrorForLog(err))
		e = fault{503, "SERVICE_UNAVAILABLE", "服务暂不可用，请保留追踪编号"}
	}
	respond(w, e.status, map[string]any{"code": e.code, "message": e.message, "trace_id": w.Header().Get("X-Request-Id"), "retryable": e.status == 429 || e.status >= 500, "details": details})
}
func respond(w http.ResponseWriter, status int, data any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(data)
}
func decode(w http.ResponseWriter, r *http.Request, dst any) error {
	reader := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	reader.DisallowUnknownFields()
	if err := reader.Decode(dst); err != nil {
		return invalid
	}
	if reader.Decode(new(any)) != io.EOF {
		return invalid
	}
	return nil
}
func list(w http.ResponseWriter, items []map[string]any) {
	if items == nil {
		items = []map[string]any{}
	}
	respond(w, 200, map[string]any{"items": items, "next_cursor": nil})
}
func bearer(r *http.Request) string {
	typ, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(typ, "Bearer") || len(token) != 43 {
		return ""
	}
	return token
}
func (s *Server) portal(fn AuthHandler) http.HandlerFunc {
	return wrap(func(w http.ResponseWriter, r *http.Request) error {
		c, err := r.Cookie("yue_session")
		if err != nil {
			return unauth
		}
		id, err := authPortal(r.Context(), s.DB, c.Value, s.authMethod())
		if err != nil {
			return err
		}
		requireCSRF := s.oidc != nil || r.Pattern == "POST /api/v1/me/client-setup"
		if r.Method != http.MethodGet && r.Method != http.MethodHead && (!s.validOrigin(r) || (requireCSRF &&
			subtle.ConstantTimeCompare([]byte(r.Header.Get("X-CSRF-Token")), []byte(sessionCSRF(c.Value))) != 1)) {
			return denied
		}
		if id.TenantStatus != "active" && !restrictedTenantPath(r) {
			return tenantUnavailable(id.TenantStatus)
		}
		return fn(w, r, id)
	})
}
func authPortal(ctx context.Context, db queryer, token, authMethod string) (Identity, error) {
	var id Identity
	var zone string
	err := db.QueryRowContext(ctx, `SELECT t.id,t.name,m.id,m.name,m.role,m.department,COALESCE(dept.name,''),t.status,t.billing_timezone
		FROM sessions s JOIN members m ON m.id=s.member JOIN tenants t ON t.id=m.tenant LEFT JOIN departments dept ON dept.id=m.department AND dept.tenant=m.tenant
		WHERE s.token=$1 AND s.expires>$2 AND s.auth_method=$3 AND m.active=1 AND `+portalTenantAccess,
		protocol.SHA([]byte(token)), time.Now().Unix(), authMethod).Scan(&id.Tenant, &id.TenantName, &id.Member, &id.Name, &id.Role, &id.Department, &id.DepartmentName, &id.TenantStatus, &zone)
	if err == nil {
		id.billingZone, err = loadBillingLocation(zone)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return id, unauth
	}
	return id, err
}

func (s *Server) lockPortal(r *http.Request, tx *sql.Tx, expected Identity) error {
	if err := s.dialect.Lock(r.Context(), tx, "tenant", expected.Tenant); err != nil {
		return err
	}
	c, err := r.Cookie("yue_session")
	if err != nil {
		return unauth
	}
	current, err := authPortal(r.Context(), tx, c.Value, s.authMethod())
	if err != nil {
		return err
	}
	if current != expected {
		return conflict
	}
	return nil
}

func (s *Server) lockDevice(r *http.Request, tx *sql.Tx, expected Identity) error {
	if err := s.dialect.Lock(r.Context(), tx, "tenant", expected.Tenant); err != nil {
		return err
	}
	current, err := authDevice(r.Context(), tx, "device", bearer(r))
	if errors.Is(err, sql.ErrNoRows) {
		return unauth
	}
	if err != nil {
		return err
	}
	if current != expected {
		return conflict
	}
	return nil
}

func (s *Server) device(fn AuthHandler) http.HandlerFunc {
	return wrap(func(w http.ResponseWriter, r *http.Request) error {
		b := bearer(r)
		if b == "" {
			return unauth
		}
		i, err := authDevice(r.Context(), s.DB, "device", b)
		if errors.Is(err, sql.ErrNoRows) {
			return unauth
		}
		if err != nil {
			return err
		}
		if strings.HasPrefix(r.URL.Path, "/api/v1/devices/") && r.PathValue("id") != i.Device {
			return notFound
		}
		return fn(w, r, i)
	})
}
func (s *Server) validOrigin(r *http.Request) bool {
	return r.Header.Get("Origin") == s.Config.PublicURL && r.Header.Get("Sec-Fetch-Site") != "cross-site"
}

type rateHit struct {
	since time.Time
	hits  int
}
type rateGate struct {
	mu         sync.Mutex
	keys       map[string]rateHit
	last       time.Time
	trustProxy bool
}

func newRateGate(trustProxy bool) *rateGate {
	return &rateGate{keys: make(map[string]rateHit), trustProxy: trustProxy}
}

func proxyTrust(raw string) func(netip.Addr) bool {
	if strings.TrimSpace(raw) == "" {
		return func(ip netip.Addr) bool { return ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() }
	}
	var prefixes []netip.Prefix
	for part := range strings.SplitSeq(raw, ",") {
		part = strings.TrimSpace(part)
		if prefix, err := netip.ParsePrefix(part); err == nil {
			prefixes = append(prefixes, prefix)
		} else if ip, err := netip.ParseAddr(part); err == nil {
			ip = ip.Unmap()
			prefixes = append(prefixes, netip.PrefixFrom(ip, ip.BitLen()))
		}
	}
	return func(ip netip.Addr) bool {
		for _, prefix := range prefixes {
			if prefix.Contains(ip) {
				return true
			}
		}
		return false
	}
}

func clientIP(value string) netip.Addr {
	value = strings.TrimSpace(value)
	if addr, err := netip.ParseAddrPort(value); err == nil {
		return addr.Addr().WithZone("").Unmap()
	}
	ip, _ := netip.ParseAddr(value)
	return ip.WithZone("").Unmap()
}

func extractClientHost(r *http.Request, trustProxy bool) string {
	host := r.RemoteAddr
	if h, _, err := net.SplitHostPort(host); err == nil && h != "" {
		host = h
	}
	remote := clientIP(host)
	if !remote.IsValid() {
		return host
	}
	if !trustProxy {
		return remote.String()
	}
	trusted := proxyTrust(os.Getenv("YUE_TRUSTED_PROXIES"))
	if !trusted(remote) {
		return remote.String()
	}

	var leftmost netip.Addr
	for _, line := range slices.Backward(r.Header.Values("X-Forwarded-For")) {
		for _, item := range slices.Backward(strings.Split(line, ",")) {
			ip := clientIP(item)
			if !ip.IsValid() {
				continue
			}
			if !trusted(ip) {
				return ip.String()
			}
			leftmost = ip
		}
	}
	if leftmost.IsValid() {
		return leftmost.String()
	}
	if ip := clientIP(r.Header.Get("X-Real-IP")); ip.IsValid() {
		return ip.String()
	}
	return remote.String()
}

func (g *rateGate) limit(group string, limit int, next Handler) Handler {
	return func(w http.ResponseWriter, r *http.Request) error {
		host := extractClientHost(r, g.trustProxy)
		key := group + ":" + host
		now := time.Now()
		g.mu.Lock()
		if now.Sub(g.last) > time.Minute {
			for k, v := range g.keys {
				if now.Sub(v.since) > time.Minute {
					delete(g.keys, k)
				}
			}
			g.last = now
		}
		v := g.keys[key]
		if now.Sub(v.since) > time.Minute {
			v = rateHit{since: now}
		}
		v.hits++
		g.keys[key] = v
		g.mu.Unlock()
		if v.hits > limit {
			return fault{429, "RATE_LIMIT", "操作过于频繁，请稍后重试"}
		}
		return next(w, r)
	}
}
func (s *Server) session(w http.ResponseWriter, ctx context.Context, member string) error {
	if err := s.setPortalSession(w, ctx, member, "preview"); err != nil {
		return err
	}
	respond(w, 200, map[string]bool{"ok": true})
	return nil
}
func (s *Server) setPortalSession(w http.ResponseWriter, ctx context.Context, member, method string) error {
	raw := protocol.Token()
	exp := time.Now().Add(8 * time.Hour)
	if _, err := s.DB.ExecContext(ctx, "INSERT INTO sessions(token,member,expires,auth_method) VALUES($1,$2,$3,$4)", protocol.SHA([]byte(raw)), member, exp.Unix(), method); err != nil {
		return err
	}
	s.writePortalCookie(w, raw, exp)
	return nil
}

func (s *Server) writePortalCookie(w http.ResponseWriter, raw string, exp time.Time) {
	http.SetCookie(w, &http.Cookie{Name: "yue_session", Value: raw, Path: "/", Expires: exp, HttpOnly: true, Secure: strings.HasPrefix(s.Config.PublicURL, "https:"), SameSite: http.SameSiteStrictMode})
}

type accountAttempts struct {
	failures []time.Time
	pending  int
}

type accountThrottle struct {
	mu        sync.Mutex
	accounts  map[string]*accountAttempts
	lastPrune time.Time
}

// Reserve a slot during authentication so concurrent requests cannot bypass the limit.
func (a *accountThrottle) begin(key string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	cutoff := now.Add(-time.Minute)
	if a.accounts == nil {
		a.accounts = make(map[string]*accountAttempts)
	}
	if !a.lastPrune.After(cutoff) {
		for id, v := range a.accounts {
			if v.pending == 0 && (len(v.failures) == 0 || !v.failures[len(v.failures)-1].After(cutoff)) {
				delete(a.accounts, id)
			}
		}
		a.lastPrune = now
	}
	v := a.accounts[key]
	if v == nil {
		v = &accountAttempts{}
		a.accounts[key] = v
	}
	for len(v.failures) > 0 && !v.failures[0].After(cutoff) {
		v.failures = v.failures[1:]
	}
	if len(v.failures)+v.pending >= 15 {
		return false
	}
	v.pending++
	return true
}

func (a *accountThrottle) finish(key string, err error) {
	a.mu.Lock()
	defer a.mu.Unlock()
	v := a.accounts[key]
	v.pending--
	if err == nil {
		v.failures = nil
	} else if errors.Is(err, unauth) || errors.Is(err, invalidCredentials) {
		v.failures = append(v.failures, time.Now())
	}
	if v.pending == 0 && len(v.failures) == 0 {
		delete(a.accounts, key)
	}
}

func loginThrottleKey(ident, secret string, selfHosted bool) string {
	account := strings.TrimSpace(ident)
	if account == "" && selfHosted {
		if left, _, ok := strings.Cut(secret, ":"); ok {
			account = strings.TrimSpace(left)
		}
	}
	if account != "" {
		// Keep per-key memory bounded even for unusually long identifiers.
		return protocol.SHA([]byte(strings.ToLower(account)))
	}
	return ""
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) error {
	if !s.validOrigin(r) {
		return denied
	}
	var input struct {
		Account  string `json:"account"`
		Username string `json:"username"`
		Email    string `json:"email"`
		Code     string `json:"code"`
		Password string `json:"password"`
	}
	if err := decode(w, r, &input); err != nil {
		return err
	}
	ident := firstNonEmptyString(input.Account, input.Username, input.Email)
	secret := input.Code
	if secret == "" {
		secret = input.Password
	}
	key := loginThrottleKey(ident, secret, s.Config.SelfHosted)
	if key != "" && !s.loginAttempts.begin(key) {
		return fault{429, "RATE_LIMIT", "操作过于频繁，请稍后重试"}
	}
	member, err := s.resolveLoginMember(r.Context(), ident, secret)
	if key != "" {
		s.loginAttempts.finish(key, err)
	}
	if err != nil {
		return err
	}
	return s.session(w, r.Context(), member)
}
func (s *Server) logout(w http.ResponseWriter, r *http.Request, i Identity) error {
	c, _ := r.Cookie("yue_session")
	if _, err := s.DB.Exec("DELETE FROM sessions WHERE token=$1", protocol.SHA([]byte(c.Value))); err != nil {
		return err
	}
	http.SetCookie(w, &http.Cookie{Name: "yue_session", Path: "/", MaxAge: -1, HttpOnly: true, Secure: strings.HasPrefix(s.Config.PublicURL, "https:"), SameSite: http.SameSiteStrictMode})
	respond(w, 200, map[string]bool{"ok": true})
	return nil
}
func sessionCSRF(raw string) string {
	return protocol.Challenge("YUE portal CSRF v1:" + raw)
}
func (s *Server) me(w http.ResponseWriter, r *http.Request, i Identity) error {
	c, err := r.Cookie("yue_session")
	if err != nil {
		return unauth
	}
	var region string
	if err = s.DB.QueryRowContext(r.Context(), "SELECT service_region FROM tenants WHERE id=$1", i.Tenant).Scan(&region); err != nil {
		return err
	}
	caps := s.Caps()
	current := map[string]any{"tenant_timezone": i.billingLocation().String(), "service_region": region, "member_id": i.Member, "display_name": i.Name, "tenant_id": i.Tenant, "tenant_name": i.TenantName, "tenant_status": i.TenantStatus, "role": i.Role, "demo": s.Config.Demo, "self_hosted": s.Config.SelfHosted, "edition": string(caps.Edition), "brand_name": s.BrandName(), "billing_mode": s.BillingMode(), "currency": s.Currency(), "fx_cny_per_usd": fxCNYPerUSD(), "capabilities": caps, "csrf_token": sessionCSRF(c.Value)}
	if s.oidc != nil {
		options, err := otherMemberships(r.Context(), s.DB, i.Member)
		if err != nil {
			return err
		}
		current["other_memberships"] = options
	}
	respond(w, 200, current)
	return nil
}
func (s *Server) mutate(w http.ResponseWriter, r *http.Request, i Identity, input any, fn func(*sql.Tx) (any, error)) error {
	return s.mutateStatus(w, r, i, input, http.StatusOK, fn)
}

func (s *Server) mutateStatus(w http.ResponseWriter, r *http.Request, i Identity, input any, status int, fn func(*sql.Tx) (any, error)) error {
	return s.mutateForTenant(w, r, i, input, status, i.Tenant, fn)
}

func (s *Server) lockTenants(ctx context.Context, tx *sql.Tx, ids ...string) error {
	slices.Sort(ids)
	for _, id := range slices.Compact(ids) {
		if err := s.dialect.Lock(ctx, tx, "tenant", id); err != nil {
			return err
		}
	}
	return nil
}

func (s *Server) mutateForTenant(w http.ResponseWriter, r *http.Request, i Identity, input any, status int, target string, fn func(*sql.Tx) (any, error)) error {
	key := r.Header.Get("Idempotency-Key")
	if len(key) < 8 || len(key) > 128 {
		return fault{400, "IDEMPOTENCY_REQUIRED", "请提供有效的操作编号"}
	}
	digest := protocol.SHA([]byte(j(input)))
	route := r.Method + " " + r.URL.Path
	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if target != i.Tenant {
		if err = s.lockTenants(r.Context(), tx, i.Tenant, target); err != nil {
			return err
		}
	}
	if err = s.lockPortal(r, tx, i); err != nil {
		return err
	}
	var previous, body string
	err = tx.QueryRow("SELECT digest,body FROM idempotency WHERE tenant=$1 AND subject=$2 AND route=$3 AND key=$4", i.Tenant, i.Member, route, key).Scan(&previous, &body)
	if err == nil {
		if previous != digest {
			return conflict
		}
		respondMutation(w, status, body)
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	output, err := fn(tx)
	if err != nil {
		return err
	}
	if _, err = tx.Exec("INSERT INTO idempotency(tenant,subject,route,key,digest,body,expires) VALUES($1,$2,$3,$4,$5,$6,$7)", i.Tenant, i.Member, route, key, digest, j(output), time.Now().Add(30*24*time.Hour).Unix()); err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	respondMutation(w, status, j(output))
	return nil
}

func respondMutation(w http.ResponseWriter, status int, body string) {
	if status == http.StatusNoContent {
		w.WriteHeader(status)
		return
	}
	var version struct {
		Version json.RawMessage `json:"version"`
		Record  int64           `json:"record_version"`
	}
	if json.Unmarshal([]byte(body), &version) == nil {
		n := version.Record
		if n == 0 {
			_ = json.Unmarshal(version.Version, &n)
		}
		if n > 0 {
			w.Header().Set("ETag", strconv.Quote(strconv.FormatInt(n, 10)))
		}
	}
	respond(w, status, json.RawMessage(body))
}
