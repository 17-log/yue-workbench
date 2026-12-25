package management

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/17-log/yue-workbench/internal/artifactstore"
	"github.com/17-log/yue-workbench/internal/database"
	"github.com/17-log/yue-workbench/internal/edition"
	"github.com/17-log/yue-workbench/internal/ledger"
	"github.com/17-log/yue-workbench/internal/web"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

const schema = `
CREATE TABLE IF NOT EXISTS tenants(id TEXT PRIMARY KEY, name TEXT NOT NULL, active INTEGER NOT NULL DEFAULT 1);
CREATE TABLE IF NOT EXISTS members(id TEXT PRIMARY KEY, tenant TEXT NOT NULL REFERENCES tenants(id), name TEXT NOT NULL, active INTEGER NOT NULL DEFAULT 1, role TEXT NOT NULL, login TEXT UNIQUE, department TEXT NOT NULL DEFAULT '');
CREATE TABLE IF NOT EXISTS departments(id TEXT PRIMARY KEY, tenant TEXT NOT NULL REFERENCES tenants(id), name TEXT NOT NULL, UNIQUE(tenant,name));
CREATE TABLE IF NOT EXISTS invites(id TEXT PRIMARY KEY, tenant TEXT NOT NULL, member TEXT NOT NULL, token TEXT UNIQUE NOT NULL, expires INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS sessions(token TEXT PRIMARY KEY, member TEXT NOT NULL REFERENCES members(id), expires INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS authorizations(id TEXT PRIMARY KEY, device_code TEXT UNIQUE NOT NULL, user_code TEXT NOT NULL, challenge TEXT NOT NULL, alias TEXT NOT NULL, os TEXT NOT NULL, build TEXT NOT NULL, arch TEXT NOT NULL, version TEXT NOT NULL, expires INTEGER NOT NULL, member TEXT, attempts INTEGER NOT NULL DEFAULT 0, state TEXT NOT NULL DEFAULT 'pending', poll INTEGER NOT NULL DEFAULT 0);
CREATE TABLE IF NOT EXISTS model_policies(tenant TEXT NOT NULL, subject TEXT NOT NULL, allowed INTEGER NOT NULL, PRIMARY KEY(tenant,subject));
CREATE TABLE IF NOT EXISTS devices(id TEXT PRIMARY KEY, tenant TEXT NOT NULL REFERENCES tenants(id), member TEXT NOT NULL REFERENCES members(id), alias TEXT NOT NULL, os TEXT NOT NULL, build TEXT NOT NULL, arch TEXT NOT NULL, agent TEXT NOT NULL, token TEXT UNIQUE NOT NULL, expires INTEGER NOT NULL, revoked INTEGER NOT NULL DEFAULT 0, heartbeat INTEGER NOT NULL DEFAULT 0, client TEXT NOT NULL DEFAULT '', validation TEXT NOT NULL DEFAULT '{}');
CREATE TABLE IF NOT EXISTS model_credentials(token TEXT PRIMARY KEY, device TEXT NOT NULL REFERENCES devices(id), expires INTEGER NOT NULL);
CREATE INDEX IF NOT EXISTS model_by_device ON model_credentials(device);
CREATE TABLE IF NOT EXISTS skills(id TEXT PRIMARY KEY, tenant TEXT NOT NULL REFERENCES tenants(id), author TEXT NOT NULL REFERENCES members(id), slug TEXT NOT NULL, name TEXT NOT NULL, summary TEXT NOT NULL, department TEXT NOT NULL DEFAULT '', UNIQUE(tenant,slug));
CREATE TABLE IF NOT EXISTS skill_versions(id TEXT PRIMARY KEY, skill TEXT NOT NULL REFERENCES skills(id), author TEXT NOT NULL REFERENCES members(id), version TEXT NOT NULL, state TEXT NOT NULL, manifest BLOB NOT NULL, archive BLOB NOT NULL, signature BLOB, reason TEXT NOT NULL DEFAULT '', created INTEGER NOT NULL, UNIQUE(skill,version));
CREATE TABLE IF NOT EXISTS tasks(id TEXT PRIMARY KEY, tenant TEXT NOT NULL, member TEXT NOT NULL, device TEXT NOT NULL REFERENCES devices(id), creator TEXT NOT NULL, action TEXT NOT NULL, skill TEXT NOT NULL, status TEXT NOT NULL, created INTEGER NOT NULL, expires INTEGER NOT NULL, generation INTEGER NOT NULL DEFAULT 0, lease_until INTEGER NOT NULL DEFAULT 0, stage TEXT NOT NULL DEFAULT '', err TEXT NOT NULL DEFAULT '', cancel INTEGER NOT NULL DEFAULT 0);
CREATE INDEX IF NOT EXISTS tasks_device ON tasks(device,status,created);
CREATE TABLE IF NOT EXISTS task_events(task TEXT NOT NULL REFERENCES tasks(id), generation INTEGER NOT NULL, event_key TEXT NOT NULL, state TEXT NOT NULL, stage TEXT NOT NULL, created INTEGER NOT NULL, PRIMARY KEY(task,generation,event_key));
CREATE TABLE IF NOT EXISTS idempotency(tenant TEXT NOT NULL, subject TEXT NOT NULL, route TEXT NOT NULL, key TEXT NOT NULL, digest TEXT NOT NULL, body TEXT NOT NULL, PRIMARY KEY(tenant,subject,route,key));
CREATE TABLE IF NOT EXISTS audit(id TEXT PRIMARY KEY, tenant TEXT NOT NULL, actor TEXT NOT NULL, action TEXT NOT NULL, target TEXT NOT NULL, detail TEXT NOT NULL, created INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS topups(id TEXT PRIMARY KEY, tenant TEXT NOT NULL, member TEXT NOT NULL, amount INTEGER NOT NULL, reference TEXT NOT NULL, status TEXT NOT NULL, created INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS budget_requests(id TEXT PRIMARY KEY, tenant TEXT NOT NULL, member TEXT NOT NULL, amount INTEGER NOT NULL, reason TEXT NOT NULL, state TEXT NOT NULL, created INTEGER NOT NULL);
`

const skillInvocationSchema = `
ALTER TABLE usage_requests ADD COLUMN skill_slug TEXT NOT NULL DEFAULT '';
ALTER TABLE usage_requests ADD COLUMN skill_version TEXT NOT NULL DEFAULT '';
ALTER TABLE usage_requests ADD COLUMN skill_invocation_key TEXT NOT NULL DEFAULT '';
CREATE INDEX IF NOT EXISTS usage_tenant_skill_created ON usage_requests(tenant, skill_slug, created);
`

const authLoginCleanupSchema = `
UPDATE members SET login=NULL WHERE password_hash LIKE 'argon2id$%' AND TRIM(COALESCE(username,''))<>'';
`

const tenantRoutePausesSchema = `
CREATE TABLE route_pauses_v2 (
    tenant TEXT NOT NULL DEFAULT '',
    route TEXT NOT NULL,
    request TEXT NOT NULL,
    event_id TEXT NOT NULL DEFAULT '',
    PRIMARY KEY(tenant, route)
);
INSERT INTO route_pauses_v2(tenant, route, request, event_id)
SELECT COALESCE((SELECT u.tenant FROM usage_requests u WHERE u.id=p.request), ''), p.route, p.request, p.event_id
FROM route_pauses p;
DROP TABLE route_pauses;
ALTER TABLE route_pauses_v2 RENAME TO route_pauses;
CREATE INDEX IF NOT EXISTS route_pauses_route ON route_pauses(route);
`

const prodHotIndexesSchema = `
CREATE INDEX IF NOT EXISTS usage_tenant_month_state_member ON usage_requests(tenant, month, state, member);
CREATE INDEX IF NOT EXISTS usage_inflight_created ON usage_requests(state, created) WHERE state IN ('reserved','dispatched');
CREATE INDEX IF NOT EXISTS sessions_expires ON sessions(expires);
CREATE INDEX IF NOT EXISTS authorizations_expires ON authorizations(expires);
DROP INDEX IF EXISTS usage_member_order;
`

type Config struct {
	CLIReleaseDir                             string
	DownloadsSHA256                           string
	PublicURL, GatewayURL, DataDir, Downloads string
	Mode, PostgresURL                         string
	Demo                                      bool
	SelfHosted                                bool
	HideTenantWholesaleCost                   bool
	TrustProxy                                bool
	AllowLANHTTP                              bool
	RequireDurableBilling                     bool
	ModelRoutes                               []ModelRouteConfig
	PrimaryProcessing                         ModelProcessing
	ProcessingOperator                        string
	Upstream, UpstreamKey, Model              string
	InputLimit, OutputLimit                   int64
	CountUpstreamInput                        bool
	Price                                     ledger.Price
	OIDC                                      *OIDCConfig
	BootstrapEmail                            string
	MeteringSource, MeteringKey               string
	SMTP                                      *SMTPConfig
	S3                                        *artifactstore.S3Config
	Signing                                   SigningConfig
	Edition                                   string
	Caps                                      edition.Capabilities
	BrandName                                 string
	BillingMode                               string
	Currency                                  string
	SeedSkills                                string
}

type Server struct {
	downloads      web.Downloads
	DB             *sql.DB
	ReadDB         *sql.DB
	Config         Config
	signer         protocol.MessageSigner
	trust          protocol.Trust
	trustBundle    protocol.TrustBundle
	selfHostedRoot string
	urlKey         []byte
	channelKey     []byte
	dialect        database.Dialect
	inviteKey      []byte
	oidc           *loginOIDC
	smtp           *smtpSender
	upstreamHTTP   *http.Client
	opsRuntime     *channelRuntimeTracker
	guard          *gatewayGuardTracker
	inputCounter   string
	modelRoutes    map[string]modelRoute
	blobs          artifactstore.Store
	artifactDir    string

	*serverState
}

// Server copies that share pools must also share locks and background work.
type serverState struct {
	notifyCtx        context.Context
	notifyCancel     context.CancelFunc
	notifyWG         sync.WaitGroup
	notifySem        chan struct{}
	notifyInFlightMu sync.Mutex
	notifyInFlight   map[string]struct{}
	notifyCloseOnce  sync.Once
	closeErr         error

	metricsMu       sync.Mutex
	metricsCache    map[string]usageMetricsCacheEntry
	metricsCacheTTL time.Duration
	loginAttempts   accountThrottle
	cliHash         struct {
		mu sync.Mutex
		m  map[cliHashKey]string
	}
}

func Open(cfg Config) (*Server, error) {
	explicitEdition := strings.TrimSpace(cfg.Edition) != "" || cfg.Caps.Edition != ""
	cfg.Caps = edition.ResolveForConfig(cfg.Edition, cfg.Caps, cfg.SelfHosted)
	if cfg.Caps.Edition == edition.Community && !cfg.Demo {
		cfg.SelfHosted = true
	}
	if strings.TrimSpace(cfg.BrandName) == "" {
		cfg.BrandName = cfg.Caps.DefaultBrandName
	}
	cfg.BillingMode = edition.NormalizeBillingMode(cfg.BillingMode, cfg.Caps.BillingModeDefault)
	cfg.Currency = edition.NormalizeCurrency(cfg.Currency, cfg.Caps.DefaultCurrency)
	if strings.TrimSpace(cfg.SeedSkills) == "" && strings.TrimSpace(os.Getenv("YUE_SEED_SKILLS")) == "" && explicitEdition && !cfg.Demo && !cfg.Caps.SeedDemoSkills {
		cfg.SeedSkills = "none"
	}
	if cfg.Mode == "management" {
		cfg.UpstreamKey = ""
	}
	counter, err := configureInputCounter(cfg)
	if err != nil {
		return nil, err
	}
	if !cfg.PrimaryProcessing.valid() || !validProcessingLabel(cfg.ProcessingOperator, 200) {
		return nil, errors.New("invalid public data-processing metadata")
	}
	routes, err := openModelRoutes(cfg)
	if err != nil {
		return nil, err
	}
	if (cfg.MeteringKey != "" || cfg.MeteringSource != "") &&
		(len(cfg.MeteringKey) < 32 || !bounded(cfg.MeteringSource, 128) || cfg.Model == "") {
		return nil, errors.New("metering requires a source name, model and independent key of at least 32 characters")
	}
	if err := os.MkdirAll(cfg.DataDir, 0700); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	db, dialect, err := database.Open(ctx, cfg.PostgresURL, filepath.Join(cfg.DataDir, "workbench.db"), schema+ledger.Schema, identitySchema, oidcSchema, deliverySchema, organizationSchema, releaseSchema, supportSchema, inventorySchema, detailsSchema, skillTicketSchema, skillCatalogSchema, membershipContextSchema, exportSchema, tenantPlatformSchema, pricingSchema, ledger.OutcomeSchema, usageEventSchema, signingSchema, devicePolicySchema, deviceReportSchema, taskResourceSchema, ledger.UsageBoundsSchema, ledger.ReviewSchema, ledger.AccountRecoverySchema, usageStatementSchema, monthlyBillSchema, sampleUsageSchema, skillEvidenceSchema, auditSchema, skillActivitySchema, deploymentSchema, organizationConsoleSchema, desktopSampleSchema, desktopEvidenceSchema, pilotObservationSchema, rolloutHistorySchema, rolloutCompletionSchema, deploymentStatusSchema, deploymentInstallerSchema, deviceUpgradeSchema, memberDeviceSchema, deviceDirectorySchema, ledger.BudgetPolicySchema, memberDefaultBudgetSchema, budgetRequestPolicySchema, defaultSkillsSchema, modelGrantSchema, tenantSettingsSchema, manualSkillDiscoverySchema, skillScanSchema, modelChannelSchema, connectorSchema, govFinopsSchema, gatewayOpsSchema, gatewayGuardSchema, skillInvocationSchema,
		authLoginCleanupSchema, tenantRoutePausesSchema, prodHotIndexesSchema, clientScopesSchema)
	if err != nil {
		return nil, err
	}
	channelKey, err := loadChannelSecretKey(cfg.DataDir)
	if err != nil {
		db.Close()
		return nil, err
	}
	readDB := db
	if dialect == database.SQLite {
		readDB, err = database.OpenSQLiteReadPool(filepath.Join(cfg.DataDir, "workbench.db"))
		if err != nil {
			db.Close()
			return nil, err
		}
	}
	notifyCtx, notifyCancel := context.WithCancel(context.Background())
	server := &Server{
		DB: db, ReadDB: readDB, Config: cfg, dialect: dialect, channelKey: channelKey,
		upstreamHTTP: upstreamClient, opsRuntime: newChannelRuntimeTracker(), guard: &gatewayGuardTracker{},
		inputCounter: counter, modelRoutes: routes, artifactDir: filepath.Join(cfg.DataDir, "artifact-data"),
		serverState: &serverState{
			notifyCtx:       notifyCtx,
			notifyCancel:    notifyCancel,
			notifySem:       make(chan struct{}, 4),
			notifyInFlight:  make(map[string]struct{}),
			metricsCache:    make(map[string]usageMetricsCacheEntry),
			metricsCacheTTL: 15 * time.Second,
		},
	}
	if err = server.ensureChannelHAMigrated(ctx); err != nil {
		server.Close()
		return nil, err
	}
	if cfg.Mode != "gateway" {
		var rootSHA256 string
		if root, err := protocol.DecodePublicKey(cfg.Signing.Root); err == nil {
			rootSHA256 = protocol.SHA(root)
		}
		server.downloads, err = web.OpenDownloads(cfg.Downloads, cfg.Demo || cfg.SelfHosted, cfg.DownloadsSHA256, rootSHA256)
		if err != nil {
			server.Close()
			return nil, fmt.Errorf("configure installer downloads: %w", err)
		}
		server.inviteKey, err = loadSecret(cfg.DataDir, "invitation-delivery.key", 32)
		if err == nil {
			server.urlKey, err = loadSecret(cfg.DataDir, "temporary-url.key", 32)
		}
		if err == nil {
			server.oidc, err = openOIDC(ctx, cfg.OIDC, cfg.PublicURL)
		}
		if err == nil {
			server.smtp, err = openSMTP(cfg.SMTP)
		}
		if err == nil {
			server.blobs = artifactstore.Local{Dir: server.artifactDir}
			if cfg.S3 != nil {
				server.blobs, err = artifactstore.OpenS3(*cfg.S3)
			}
		}
		if err == nil {
			err = server.configureSigning(ctx)
		}
		if err == nil {
			err = server.activateTrust(ctx)
		}
		if err != nil {
			server.Close()
			return nil, err
		}
	}
	return server, nil
}

func (s *Server) readDB() *sql.DB {
	if s.ReadDB != nil {
		return s.ReadDB
	}
	return s.DB
}

// Close stops quota checks before releasing the database pools.
func (s *Server) Close() error {
	if s.serverState == nil {
		return s.closePools()
	}
	s.notifyCloseOnce.Do(func() {
		// Serialize cancellation with the last possible notifyWG.Add.
		s.notifyInFlightMu.Lock()
		if s.notifyCancel != nil {
			s.notifyCancel()
		}
		s.notifyInFlightMu.Unlock()
		s.notifyWG.Wait()
		s.closeErr = s.closePools()
	})
	return s.closeErr
}

func (s *Server) closePools() error {
	var readErr, writeErr error
	if s.ReadDB != nil && s.ReadDB != s.DB {
		readErr = s.ReadDB.Close()
	}
	if s.DB != nil {
		writeErr = s.DB.Close()
	}
	return errors.Join(readErr, writeErr)
}

func (s *Server) Caps() edition.Capabilities {
	return edition.ResolveForConfig(s.Config.Edition, s.Config.Caps, s.Config.SelfHosted)
}

func (s *Server) BrandName() string {
	if b := strings.TrimSpace(s.Config.BrandName); b != "" {
		return b
	}
	return s.Caps().DefaultBrandName
}

func (s *Server) BillingMode() string {
	return edition.NormalizeBillingMode(s.Config.BillingMode, s.Caps().BillingModeDefault)
}

func (s *Server) Currency() string {
	return edition.NormalizeCurrency(s.Config.Currency, s.Caps().DefaultCurrency)
}

func (s *Server) Ledger() ledger.Ledger {
	return ledger.Ledger{DB: s.DB, Dialect: s.dialect, CheckSettlement: func(ctx context.Context, tx *sql.Tx) error {
		return s.requireBillingStorage(ctx, tx)
	}}
}

func (s *Server) TrustRoot() string {
	if s.Config.Signing.Root != "" {
		return s.Config.Signing.Root
	}
	return s.selfHostedRoot
}

func (s *Server) HasAnyTenant(ctx context.Context) (bool, error) {
	var count int
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM tenants").Scan(&count); err != nil {
		return false, err
	}
	return count > 0, nil
}

func loadKey(dir string) (ed25519.PrivateKey, error) {
	raw, err := loadSecret(dir, "test-signing-key.ed25519", ed25519.SeedSize)
	if err != nil {
		return nil, err
	}
	return ed25519.NewKeyFromSeed(raw), nil
}

func loadChannelSecretKey(dir string) ([]byte, error) {
	if encoded := os.Getenv("YUE_CHANNEL_SECRET_KEY"); encoded != "" {
		raw, err := base64.StdEncoding.DecodeString(encoded)
		if err != nil || len(raw) != 32 {
			return nil, errors.New("YUE_CHANNEL_SECRET_KEY must be 32 bytes base64-encoded")
		}
		return raw, nil
	}
	return loadSecret(dir, "model-channels.key", 32)
}

func loadSecret(dir, name string, size int) ([]byte, error) {
	target := filepath.Join(dir, name)
	raw, err := os.ReadFile(target)
	if errors.Is(err, os.ErrNotExist) {
		raw = make([]byte, size)
		if _, err = io.ReadFull(rand.Reader, raw); err != nil {
			return nil, err
		}
		// Write and sync the complete secret before publishing it. Link avoids
		// replacing the file if another management instance starts in parallel.
		f, err := os.CreateTemp(dir, ".yue-key-*")
		if err != nil {
			return nil, err
		}
		defer os.Remove(f.Name())
		if _, err = f.Write(raw); err == nil {
			err = f.Sync()
		}
		closeErr := f.Close()
		if err != nil {
			return nil, err
		}
		if closeErr != nil {
			return nil, closeErr
		}
		if err = os.Link(f.Name(), target); errors.Is(err, os.ErrExist) {
			raw, err = os.ReadFile(target)
		}
	}
	if err != nil {
		return nil, err
	}
	if len(raw) != size {
		return nil, fmt.Errorf("invalid key file %s", name)
	}
	return raw, nil
}

type Identity struct {
	Tenant, TenantName, Member, Name, Role, Device, Department, DepartmentName, TenantStatus string
	keyAllowedModels                                                                         string
	billingZone                                                                              *time.Location
}

func (s *Server) canSeeTenantWholesale(i Identity) bool {
	if i.TenantOperator() {
		return true
	}
	if s.Config.HideTenantWholesaleCost || !s.Config.SelfHosted {
		return false
	}
	return i.Admin() || i.Role == "finance"
}

func (i Identity) Admin() bool  { return i.Role == "admin" }
func (i Identity) Review() bool { return i.Role == "admin" || i.Role == "reviewer" }

func (s *Server) Bootstrap(name, user, password string, credit int64) error {
	if name == "" || user == "" {
		return errors.New("企业与管理员名称不能为空")
	}
	var login any // Keep the legacy code lookup NULL for new administrators.
	var email string
	if s.oidc == nil {
		minLen := s.minLoginCodeLength()
		if len(password) < minLen {
			return fmt.Errorf("初始管理员登录码至少需要 %d 个字符", minLen)
		}
	} else {
		var ok bool
		email, ok = normalizedEmail(s.Config.BootstrapEmail)
		if !ok {
			return errors.New("OIDC 初始化需要有效的 YUE_ADMIN_EMAIL")
		}
	}
	if s.resolveSeedSkillsMode() != "none" {
		if err := s.ensureSkillPipelineSchema(context.Background()); err != nil {
			return err
		}
	}
	tx, err := s.DB.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.dialect.Lock(context.Background(), tx, "bootstrap", name); err != nil {
		return err
	}
	var exists int
	if err = tx.QueryRow("SELECT COUNT(*) FROM tenants WHERE name=$1", name).Scan(&exists); err != nil {
		return err
	}
	if exists != 0 {
		return errors.New("已有同名企业")
	}
	tenant, admin, seed := uuid.NewString(), uuid.NewString(), uuid.NewString()
	nowUnix := time.Now().Unix()
	adminUsername := "admin"
	if u, ok := normalizeUsername(user); ok && u != "" {
		adminUsername = u
	}
	var adminPwHash string
	if s.oidc == nil && password != "" {
		adminPwHash = memberPasswordHash(admin, password)
	}
	if _, err = tx.Exec("INSERT INTO tenants(id,name,created_at) VALUES($1,$2,$3)", tenant, name, nowUnix); err != nil {
		return err
	}
	if _, err = tx.Exec("INSERT INTO members(id,tenant,name,role,login,username,password_hash,created_at) VALUES($1,$2,$3,'admin',$4,$8,$9,$10),($5,$6,$7,'system',NULL,'','',$10)",
		admin, tenant, user, login, seed, tenant, "企业模板", adminUsername, adminPwHash, nowUnix); err != nil {
		return err
	}
	if email != "" {
		if err = attachEmail(tx, tenant, admin, email); err != nil {
			return err
		}
	}

	if _, err = tx.Exec("INSERT INTO wallets(tenant) VALUES($1)", tenant); err != nil {
		return err
	}
	if credit > 0 {
		if !s.Config.Demo && !s.Config.SelfHosted {
			return errors.New("测试余额只能在演练环境注入")
		}
		ref := "bootstrap-demo"
		if !s.Config.Demo && s.Config.SelfHosted {
			ref = "bootstrap-selfhosted"
		}
		if err = ledger.Credit(tx, tenant, ref, credit); err != nil {
			return err
		}
	}
	if err = s.seedTenantSkills(tx, tenant, seed); err != nil {
		return err
	}
	return tx.Commit()
}

type queryer interface {
	QueryRow(string, ...any) *sql.Row
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

func authDevice(ctx context.Context, db queryer, kind, token string) (Identity, error) {
	if kind == "model" && strings.HasPrefix(token, personalKeyPrefix) {
		if id, err := authMemberAPIKey(ctx, db, token); err == nil || !errors.Is(err, sql.ErrNoRows) {
			return id, err
		}
	}
	var id Identity
	var zone, query string
	if kind == "model" {
		query = `JOIN model_credentials c ON c.device=d.id AND c.token=$1 AND c.expires>$2`
	} else {
		query = `WHERE d.token=$1 AND d.expires>$2`
	}
	if kind == "model" {
		query += " WHERE 1=1"
	}
	if kind != "model" {
		query += " AND t.active=1"
	}
	err := db.QueryRowContext(ctx, `SELECT t.id,t.name,m.id,m.name,m.role,m.department,d.id,COALESCE(dept.name,''),t.status,t.billing_timezone
FROM devices d JOIN members m ON m.id=d.member AND m.tenant=d.tenant JOIN tenants t ON t.id=m.tenant LEFT JOIN departments dept ON dept.id=m.department AND dept.tenant=m.tenant `+query+
		" AND d.revoked=0 AND m.active=1", protocol.SHA([]byte(token)), time.Now().Unix()).Scan(&id.Tenant, &id.TenantName, &id.Member, &id.Name, &id.Role, &id.Department, &id.Device, &id.DepartmentName, &id.TenantStatus, &zone)
	if err == nil {
		id.billingZone, err = loadBillingLocation(zone)
	}
	return id, err
}

func audit(tx *sql.Tx, i Identity, verb, target, detail string) error {
	_, err := tx.Exec("INSERT INTO audit(id,tenant,actor,action,target,detail,created) VALUES($1,$2,$3,$4,$5,$6,$7)", uuid.NewString(), i.Tenant, i.Member, verb, target, detail, time.Now().Unix())
	return err
}

func j(v any) string { b, _ := json.Marshal(v); return string(b) }
