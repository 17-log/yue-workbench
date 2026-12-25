package management

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	mrand "math/rand/v2"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/17-log/yue-workbench/internal/database"
	"github.com/17-log/yue-workbench/internal/ledger"
	"github.com/google/uuid"
)

const channelCooldownSeconds int64 = 60

const modelChannelSchema = `
CREATE TABLE IF NOT EXISTS dynamic_model_channels (
	id TEXT PRIMARY KEY,
	tenant TEXT NOT NULL REFERENCES tenants(id),
	public_name TEXT NOT NULL,
	display_name TEXT NOT NULL,
	provider_type TEXT NOT NULL DEFAULT 'openai_compatible',
	protocol TEXT NOT NULL DEFAULT 'chat_completions',
	upstream_base_url TEXT NOT NULL,
	upstream_model TEXT NOT NULL,
	api_key_enc TEXT NOT NULL DEFAULT '',
	priority BIGINT NOT NULL DEFAULT 1,
	weight BIGINT NOT NULL DEFAULT 100,
	input_limit BIGINT NOT NULL DEFAULT 32768,
	output_limit BIGINT NOT NULL DEFAULT 4096,
	price_version TEXT NOT NULL DEFAULT 'byok-v1',
	input_price TEXT NOT NULL DEFAULT '0.00',
	cached_price TEXT NOT NULL DEFAULT '0.00',
	output_price TEXT NOT NULL DEFAULT '0.00',
	wholesale_input_micro BIGINT NOT NULL DEFAULT 0,
	wholesale_cached_micro BIGINT NOT NULL DEFAULT 0,
	wholesale_output_micro BIGINT NOT NULL DEFAULT 0,
	auto_grant INTEGER NOT NULL DEFAULT 1,
	cooldown_until BIGINT NOT NULL DEFAULT 0,
	last_error TEXT NOT NULL DEFAULT '',
	failover_count BIGINT NOT NULL DEFAULT 0,
	provider_id TEXT NOT NULL DEFAULT '',
	channel_group TEXT NOT NULL DEFAULT '',
	source_kind TEXT NOT NULL DEFAULT '',
	api_key_header TEXT NOT NULL DEFAULT '',
	custom_headers_enc TEXT NOT NULL DEFAULT '',
	proxy_url TEXT NOT NULL DEFAULT '',
	timeout_ms BIGINT NOT NULL DEFAULT 30000,
	last_probe_at BIGINT NOT NULL DEFAULT 0,
	last_probe_ok INTEGER NOT NULL DEFAULT 0,
	last_probe_latency_ms BIGINT NOT NULL DEFAULT 0,
	consecutive_failures BIGINT NOT NULL DEFAULT 0,
	drained INTEGER NOT NULL DEFAULT 0,
	processor TEXT NOT NULL DEFAULT '',
	region TEXT NOT NULL DEFAULT '',
	retention TEXT NOT NULL DEFAULT '',
	enabled INTEGER NOT NULL DEFAULT 1,
	created_at BIGINT NOT NULL,
	updated_at BIGINT NOT NULL
);
CREATE INDEX IF NOT EXISTS dynamic_model_channels_tenant ON dynamic_model_channels(tenant, enabled, public_name, priority);
CREATE TABLE IF NOT EXISTS channel_usage_daily (
	tenant TEXT NOT NULL,
	channel_id TEXT NOT NULL,
	public_name TEXT NOT NULL,
	day TEXT NOT NULL,
	requests BIGINT NOT NULL DEFAULT 0,
	failovers BIGINT NOT NULL DEFAULT 0,
	input_tokens BIGINT NOT NULL DEFAULT 0,
	cached_tokens BIGINT NOT NULL DEFAULT 0,
	output_tokens BIGINT NOT NULL DEFAULT 0,
	retail_micro BIGINT NOT NULL DEFAULT 0,
	wholesale_micro BIGINT NOT NULL DEFAULT 0,
	PRIMARY KEY(tenant, channel_id, day)
);
`

var (
	channelMigrationMu sync.Mutex
	migratedChannelDBs sync.Map // map[*sql.DB]bool
	providerSlugRegex  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,63}$`)
	querySecretRegex   = regexp.MustCompile(`(?i)((?:[?&]|\\u0026)(?:key|api_key|apikey|token|access_token|secret)=)[^&#\s"'<>]+`)
	userinfoRegex      = regexp.MustCompile(`(?i)([a-z][a-z0-9+.-]*://)[^/\s?#]*@`)
	secretScrubRegex   = regexp.MustCompile(`(?i)(sk-[A-Za-z0-9_-]{6,}|yue_sk_[A-Za-z0-9_-]{6,}|Bearer\s+[A-Za-z0-9._~+/=-]{8,}|org-[A-Za-z0-9_-]{6,}|proj_[A-Za-z0-9_-]{6,}|AIza[0-9A-Za-z_-]{20,}|xai-[A-Za-z0-9_-]{6,}|gsk_[A-Za-z0-9_-]{6,}|hf_[A-Za-z0-9_-]{6,}|gh[pousr]_[A-Za-z0-9_-]{10,}|AKIA[0-9A-Z]{16})`)
)

// OnChannelFailover is an optional hook notified asynchronously when a primary
// channel enters circuit-breaker cooldown and fails over to a backup channel.
var OnChannelFailover func(s *Server, tenant, publicName, failedChannelID, backupChannelID, reason string)

type modelChannelView struct {
	ID              string `json:"id"`
	ModelID         string `json:"model_id"`
	PublicName      string `json:"public_name"`
	DisplayName     string `json:"display_name"`
	ProviderType    string `json:"provider_type"`
	Provider        string `json:"provider"`
	Protocol        string `json:"protocol"`
	UpstreamBaseURL string `json:"upstream_base_url"`
	UpstreamURL     string `json:"upstream_url"`
	UpstreamModel   string `json:"upstream_model"`
	HasAPIKey       bool   `json:"has_api_key"`
	APIKeyHint      string `json:"api_key_hint,omitempty"`
	APIKeyMasked    string `json:"api_key_masked"`
	Priority        int64  `json:"priority"`
	Weight          int64  `json:"weight"`
	InputLimit      int64  `json:"input_limit"`
	OutputLimit     int64  `json:"output_limit"`
	PriceVersion    string `json:"price_version"`

	// Retail pricing (v0.79 + v0.80 field aliases)
	InputPrice       string `json:"input_cny_per_million"`
	CachedPrice      string `json:"cached_input_cny_per_million"`
	OutputPrice      string `json:"output_cny_per_million"`
	InputPrice1M     string `json:"input_price_cny_per_1m"`
	CachedPrice1M    string `json:"cached_price_cny_per_1m"`
	OutputPrice1M    string `json:"output_price_cny_per_1m"`
	InputPriceMicro  int64  `json:"input_price_micro"`
	CachedPriceMicro int64  `json:"cached_price_micro"`
	OutputPriceMicro int64  `json:"output_price_micro"`

	// Wholesale cost pricing (v0.80 margin accounting)
	WholesaleInput1M     string `json:"wholesale_input_cny_per_1m"`
	WholesaleCached1M    string `json:"wholesale_cached_cny_per_1m"`
	WholesaleOutput1M    string `json:"wholesale_output_cny_per_1m"`
	WholesaleInputMicro  int64  `json:"wholesale_input_micro"`
	WholesaleCachedMicro int64  `json:"wholesale_cached_micro"`
	WholesaleOutputMicro int64  `json:"wholesale_output_micro"`

	Processor           string `json:"processor,omitempty"`
	Region              string `json:"processing_region,omitempty"`
	Retention           string `json:"provider_retention,omitempty"`
	ProviderID          string `json:"provider_id,omitempty"`
	ChannelGroup        string `json:"channel_group,omitempty"`
	SourceKind          string `json:"source_kind,omitempty"`
	SourceLabel         string `json:"source_label,omitempty"`
	APIKeyHeader        string `json:"api_key_header,omitempty"`
	HasCustomHeaders    bool   `json:"has_custom_headers"`
	ProxyURL            string `json:"proxy_url,omitempty"`
	TimeoutMS           int64  `json:"timeout_ms"`
	LastProbeAt         string `json:"last_probe_at,omitempty"`
	LastProbeOK         bool   `json:"last_probe_ok"`
	LastProbeLatencyMS  int64  `json:"last_probe_latency_ms"`
	ConsecutiveFailures int64  `json:"consecutive_failures"`
	Drained             bool   `json:"drained"`
	CircuitState        string `json:"circuit_state"`
	Enabled             bool   `json:"enabled"`
	AutoGrant           bool   `json:"auto_grant"`
	Healthy             bool   `json:"healthy"`
	CooldownUntil       int64  `json:"cooldown_until"`
	LastError           string `json:"last_error"`
	FailoverCount       int64  `json:"failover_count"`
	CreatedAt           string `json:"created_at"`
	UpdatedAt           string `json:"updated_at"`
}

type modelChannelInput struct {
	ID                 string            `json:"id"`
	ModelID            string            `json:"model_id"`
	PublicName         string            `json:"public_name"`
	DisplayName        string            `json:"display_name"`
	ProviderType       string            `json:"provider_type"`
	Provider           string            `json:"provider"`
	ProviderID         string            `json:"provider_id"`
	ChannelGroup       string            `json:"channel_group"`
	SourceKind         string            `json:"source_kind"`
	Protocol           string            `json:"protocol"`
	UpstreamBaseURL    string            `json:"upstream_base_url"`
	UpstreamURL        string            `json:"upstream_url"`
	UpstreamModel      string            `json:"upstream_model"`
	APIKey             string            `json:"api_key"`
	ClearAPIKey        bool              `json:"clear_api_key"`
	APIKeyHeader       string            `json:"api_key_header"`
	CustomHeaders      map[string]string `json:"custom_headers"`
	ClearCustomHeaders bool              `json:"clear_custom_headers"`
	ClearProxy         bool              `json:"clear_proxy"`
	ProxyURL           string            `json:"proxy_url"`
	TimeoutMS          *int64            `json:"timeout_ms"`
	Drained            *bool             `json:"drained"`
	Priority           *int64            `json:"priority"`
	Weight             *int64            `json:"weight"`
	InputLimit         int64             `json:"input_limit"`
	OutputLimit        int64             `json:"output_limit"`
	PriceVersion       string            `json:"price_version"`
	InputPrice         string            `json:"input_cny_per_million"`
	CachedPrice        string            `json:"cached_input_cny_per_million"`
	OutputPrice        string            `json:"output_cny_per_million"`
	InputPrice1M       string            `json:"input_price_cny_per_1m"`
	CachedPrice1M      string            `json:"cached_price_cny_per_1m"`
	OutputPrice1M      string            `json:"output_price_cny_per_1m"`
	InputPriceMicro    *int64            `json:"input_price_micro"`
	CachedMicro        *int64            `json:"cached_price_micro"`
	OutputMicro        *int64            `json:"output_price_micro"`
	WholesaleIn1M      string            `json:"wholesale_input_cny_per_1m"`
	WholesaleCa1M      string            `json:"wholesale_cached_cny_per_1m"`
	WholesaleOut1M     string            `json:"wholesale_output_cny_per_1m"`
	WholesaleInM       string            `json:"wholesale_input_cny_per_million"`
	WholesaleCaM       string            `json:"wholesale_cached_cny_per_million"`
	WholesaleOutM      string            `json:"wholesale_output_cny_per_million"`
	WholesaleInMic     *int64            `json:"wholesale_input_micro"`
	WholesaleCaMic     *int64            `json:"wholesale_cached_micro"`
	WholesaleOutMic    *int64            `json:"wholesale_output_micro"`
	RetailDiscount     *float64          `json:"retail_discount"`
	WholDiscount       *float64          `json:"wholesale_discount"`
	Processor          string            `json:"processor"`
	Region             string            `json:"processing_region"`
	Retention          string            `json:"provider_retention"`
	Enabled            *bool             `json:"enabled"`
	AutoGrant          *bool             `json:"auto_grant"`
}

type channelCandidate struct {
	Route                modelRoute
	ChannelID            string
	ProviderID           string
	ProviderType         string
	ChannelGroup         string
	SourceKind           string
	APIKeyHeader         string
	CustomHeaders        map[string]string
	ProxyURL             string
	TimeoutMS            int64
	BaseURL              string
	AnthropicURL         string
	Priority             int64
	Weight               int64
	WholesaleInputMicro  int64
	WholesaleCachedMicro int64
	WholesaleOutputMicro int64
	AutoGrant            bool
	CooldownUntil        int64
	ConsecutiveFailures  int64
	Drained              bool
	LastError            string
	FailoverCount        int64
}

func cnyPer1MToMicro(raw string) (int64, error) {
	s := strings.TrimSpace(raw)
	if s == "" {
		return 0, nil
	}
	r, ok := new(big.Rat).SetString(s)
	if !ok || r.Sign() < 0 {
		return 0, errors.New("invalid decimal rate")
	}
	r.Mul(r, big.NewRat(1_000_000, 1))
	r.Add(r, big.NewRat(1, 2))
	quo := new(big.Int).Quo(r.Num(), r.Denom())
	if !quo.IsInt64() {
		return 0, errors.New("rate overflow")
	}
	return quo.Int64(), nil
}

func microToCNYPer1M(micro int64) string {
	if micro <= 0 {
		return "0.00"
	}
	whole := micro / 1_000_000
	frac := micro % 1_000_000
	fracStr := fmt.Sprintf("%06d", frac)
	fracStr = strings.TrimRight(fracStr, "0")
	if len(fracStr) < 2 {
		fracStr += strings.Repeat("0", 2-len(fracStr))
	}
	return fmt.Sprintf("%d.%s", whole, fracStr)
}

func floatCNYToMicro(v float64, discount float64) int64 {
	if v <= 0 || discount <= 0 {
		return 0
	}
	r := new(big.Rat).SetFloat64(v * discount * 1_000_000)
	if r == nil || r.Sign() <= 0 {
		return 0
	}
	r.Add(r, big.NewRat(1, 2))
	return new(big.Int).Quo(r.Num(), r.Denom()).Int64()
}

func collectChannelSecrets(apiKey string, headers map[string]string, proxyURL string) []string {
	var secrets []string
	if apiKey != "" {
		secrets = append(secrets, apiKey)
	}
	for _, v := range headers {
		if len(v) >= 4 {
			secrets = append(secrets, v)
			if trimmed := strings.TrimSpace(v); trimmed != v && len(trimmed) >= 4 {
				secrets = append(secrets, trimmed)
			}
		}
	}
	if proxyURL != "" {
		if u, err := url.Parse(proxyURL); err == nil && u.User != nil {
			if pw, ok := u.User.Password(); ok && pw != "" {
				secrets = append(secrets, pw)
			}
		}
	}
	return secrets
}

func scrubUpstreamSecrets(raw string, secrets ...string) string {
	var values []string
	for _, v := range secrets {
		if v == "" {
			continue
		}
		values = append(values, v)
		// Probe and failover bodies can contain JSON-escaped header values.
		if encoded, err := json.Marshal(v); err == nil && len(encoded) > len(v)+2 {
			values = append(values, string(encoded[1:len(encoded)-1]))
		}
		if escaped := url.QueryEscape(v); escaped != v {
			values = append(values, escaped)
		}
	}
	slices.SortFunc(values, func(a, b string) int { return len(b) - len(a) })
	for _, v := range values {
		raw = strings.ReplaceAll(raw, v, "[REDACTED]")
	}
	raw = userinfoRegex.ReplaceAllString(raw, "${1}***@")
	raw = querySecretRegex.ReplaceAllString(raw, "${1}[REDACTED]")
	return secretScrubRegex.ReplaceAllString(raw, "[REDACTED]")
}

func sanitizeUpstreamDiagnostic(raw string) string {
	return sanitizeUpstreamDiagnosticWithSecrets(raw)
}

func sanitizeUpstreamDiagnosticWithSecrets(raw string, secrets ...string) string {
	s := strings.TrimSpace(scrubUpstreamSecrets(raw, secrets...))
	if len(s) > 240 {
		s = s[:240] + "..."
	}
	return s
}

// ensureChannelHAMigrated idempotently upgrades v0.79 dynamic_model_channels tables
// (on both SQLite and PostgreSQL) to drop UNIQUE(tenant, public_name), add HA/margin
// columns without losing existing rows, and ensure channel_usage_daily exists.
func (s *Server) ensureChannelHAMigrated(ctx context.Context) error {
	if s == nil || s.DB == nil {
		return nil
	}
	if _, ok := migratedChannelDBs.Load(s.DB); ok {
		return nil
	}
	channelMigrationMu.Lock()
	defer channelMigrationMu.Unlock()
	if _, ok := migratedChannelDBs.Load(s.DB); ok {
		return nil
	}

	dailyDDL := `CREATE TABLE IF NOT EXISTS channel_usage_daily (
		tenant TEXT NOT NULL,
		channel_id TEXT NOT NULL,
		public_name TEXT NOT NULL,
		day TEXT NOT NULL,
		requests BIGINT NOT NULL DEFAULT 0,
		failovers BIGINT NOT NULL DEFAULT 0,
		input_tokens BIGINT NOT NULL DEFAULT 0,
		cached_tokens BIGINT NOT NULL DEFAULT 0,
		output_tokens BIGINT NOT NULL DEFAULT 0,
		retail_micro BIGINT NOT NULL DEFAULT 0,
		wholesale_micro BIGINT NOT NULL DEFAULT 0,
		PRIMARY KEY(tenant, channel_id, day)
	)`
	if _, err := s.DB.ExecContext(ctx, dailyDDL); err != nil {
		return err
	}

	if s.dialect == database.PostgreSQL {
		if err := s.migrateChannelHAPostgres(ctx); err != nil {
			return err
		}
	} else {
		if err := s.migrateChannelHASQLite(ctx); err != nil {
			return err
		}
	}
	migratedChannelDBs.Store(s.DB, true)
	return nil
}

func (s *Server) migrateChannelHAPostgres(ctx context.Context) error {
	alters := []string{
		`ALTER TABLE dynamic_model_channels ADD COLUMN IF NOT EXISTS priority BIGINT NOT NULL DEFAULT 1`,
		`ALTER TABLE dynamic_model_channels ADD COLUMN IF NOT EXISTS weight BIGINT NOT NULL DEFAULT 100`,
		`ALTER TABLE dynamic_model_channels ADD COLUMN IF NOT EXISTS wholesale_input_micro BIGINT NOT NULL DEFAULT 0`,
		`ALTER TABLE dynamic_model_channels ADD COLUMN IF NOT EXISTS wholesale_cached_micro BIGINT NOT NULL DEFAULT 0`,
		`ALTER TABLE dynamic_model_channels ADD COLUMN IF NOT EXISTS wholesale_output_micro BIGINT NOT NULL DEFAULT 0`,
		`ALTER TABLE dynamic_model_channels ADD COLUMN IF NOT EXISTS auto_grant BIGINT NOT NULL DEFAULT 1`,
		`ALTER TABLE dynamic_model_channels ADD COLUMN IF NOT EXISTS cooldown_until BIGINT NOT NULL DEFAULT 0`,
		`ALTER TABLE dynamic_model_channels ADD COLUMN IF NOT EXISTS last_error TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE dynamic_model_channels ADD COLUMN IF NOT EXISTS failover_count BIGINT NOT NULL DEFAULT 0`,
		`ALTER TABLE dynamic_model_channels ADD COLUMN IF NOT EXISTS provider_id TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE dynamic_model_channels ADD COLUMN IF NOT EXISTS channel_group TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE dynamic_model_channels ADD COLUMN IF NOT EXISTS source_kind TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE dynamic_model_channels ADD COLUMN IF NOT EXISTS api_key_header TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE dynamic_model_channels ADD COLUMN IF NOT EXISTS custom_headers_enc TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE dynamic_model_channels ADD COLUMN IF NOT EXISTS proxy_url TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE dynamic_model_channels ADD COLUMN IF NOT EXISTS timeout_ms BIGINT NOT NULL DEFAULT 30000`,
		`ALTER TABLE dynamic_model_channels ADD COLUMN IF NOT EXISTS last_probe_at BIGINT NOT NULL DEFAULT 0`,
		`ALTER TABLE dynamic_model_channels ADD COLUMN IF NOT EXISTS last_probe_ok BIGINT NOT NULL DEFAULT 0`,
		`ALTER TABLE dynamic_model_channels ADD COLUMN IF NOT EXISTS last_probe_latency_ms BIGINT NOT NULL DEFAULT 0`,
		`ALTER TABLE dynamic_model_channels ADD COLUMN IF NOT EXISTS consecutive_failures BIGINT NOT NULL DEFAULT 0`,
		`ALTER TABLE dynamic_model_channels ADD COLUMN IF NOT EXISTS drained BIGINT NOT NULL DEFAULT 0`,
	}
	for _, stmt := range alters {
		if _, err := s.DB.ExecContext(ctx, stmt); err != nil {
			return err
		}
	}
	rows, err := s.DB.QueryContext(ctx, `SELECT conname FROM pg_constraint
		WHERE conrelid = 'dynamic_model_channels'::regclass AND contype = 'u'`)
	if err != nil {
		return err
	}
	var constraints []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			rows.Close()
			return err
		}
		constraints = append(constraints, name)
	}
	rows.Close()
	for _, name := range constraints {
		if !providerSlugRegex.MatchString(name) {
			continue
		}
		if _, err := s.DB.ExecContext(ctx, `ALTER TABLE dynamic_model_channels DROP CONSTRAINT IF EXISTS `+name); err != nil {
			return err
		}
	}
	_, err = s.DB.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS dynamic_model_channels_ha_idx ON dynamic_model_channels(tenant, enabled, public_name, priority)`)
	return err
}

func (s *Server) migrateChannelHASQLite(ctx context.Context) error {
	var tableSQL string
	err := s.DB.QueryRowContext(ctx, `SELECT sql FROM sqlite_master WHERE type='table' AND name='dynamic_model_channels'`).Scan(&tableSQL)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	colRows, err := s.DB.QueryContext(ctx, `PRAGMA table_info(dynamic_model_channels)`)
	if err != nil {
		return err
	}
	cols := map[string]bool{}
	for colRows.Next() {
		var cid int
		var name, ctype string
		var notnull int
		var dflt any
		var pk int
		if err := colRows.Scan(&cid, &name, &ctype, &notnull, &dflt, &pk); err != nil {
			colRows.Close()
			return err
		}
		cols[name] = true
	}
	colRows.Close()

	hasUnique := strings.Contains(strings.ToUpper(tableSQL), "UNIQUE")
	required := []string{
		"priority", "weight", "wholesale_input_micro", "wholesale_cached_micro", "wholesale_output_micro",
		"auto_grant", "cooldown_until", "last_error", "failover_count",
		"provider_id", "channel_group", "source_kind", "api_key_header", "custom_headers_enc",
		"proxy_url", "timeout_ms", "last_probe_at", "last_probe_ok", "last_probe_latency_ms",
		"consecutive_failures", "drained",
	}
	missingCols := false
	for _, req := range required {
		if !cols[req] {
			missingCols = true
			break
		}
	}
	if !hasUnique && !missingCols {
		return nil
	}

	colOrDefault := func(col, fallback string) string {
		if cols[col] {
			return col
		}
		return fallback
	}

	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	if _, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS dynamic_model_channels_ha_mig`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `CREATE TABLE dynamic_model_channels_ha_mig (
		id TEXT PRIMARY KEY,
		tenant TEXT NOT NULL REFERENCES tenants(id),
		public_name TEXT NOT NULL,
		display_name TEXT NOT NULL,
		provider_type TEXT NOT NULL DEFAULT 'openai_compatible',
		protocol TEXT NOT NULL DEFAULT 'chat_completions',
		upstream_base_url TEXT NOT NULL,
		upstream_model TEXT NOT NULL,
		api_key_enc TEXT NOT NULL DEFAULT '',
		priority BIGINT NOT NULL DEFAULT 1,
		weight BIGINT NOT NULL DEFAULT 100,
		input_limit BIGINT NOT NULL DEFAULT 32768,
		output_limit BIGINT NOT NULL DEFAULT 4096,
		price_version TEXT NOT NULL DEFAULT 'byok-v1',
		input_price TEXT NOT NULL DEFAULT '0.00',
		cached_price TEXT NOT NULL DEFAULT '0.00',
		output_price TEXT NOT NULL DEFAULT '0.00',
		wholesale_input_micro BIGINT NOT NULL DEFAULT 0,
		wholesale_cached_micro BIGINT NOT NULL DEFAULT 0,
		wholesale_output_micro BIGINT NOT NULL DEFAULT 0,
		auto_grant INTEGER NOT NULL DEFAULT 1,
		cooldown_until BIGINT NOT NULL DEFAULT 0,
		last_error TEXT NOT NULL DEFAULT '',
		failover_count BIGINT NOT NULL DEFAULT 0,
		provider_id TEXT NOT NULL DEFAULT '',
		channel_group TEXT NOT NULL DEFAULT '',
		source_kind TEXT NOT NULL DEFAULT '',
		api_key_header TEXT NOT NULL DEFAULT '',
		custom_headers_enc TEXT NOT NULL DEFAULT '',
		proxy_url TEXT NOT NULL DEFAULT '',
		timeout_ms BIGINT NOT NULL DEFAULT 30000,
		last_probe_at BIGINT NOT NULL DEFAULT 0,
		last_probe_ok INTEGER NOT NULL DEFAULT 0,
		last_probe_latency_ms BIGINT NOT NULL DEFAULT 0,
		consecutive_failures BIGINT NOT NULL DEFAULT 0,
		drained INTEGER NOT NULL DEFAULT 0,
		processor TEXT NOT NULL DEFAULT '',
		region TEXT NOT NULL DEFAULT '',
		retention TEXT NOT NULL DEFAULT '',
		enabled INTEGER NOT NULL DEFAULT 1,
		created_at BIGINT NOT NULL,
		updated_at BIGINT NOT NULL
	)`); err != nil {
		return err
	}

	copySQL := fmt.Sprintf(`INSERT INTO dynamic_model_channels_ha_mig (
		id,tenant,public_name,display_name,provider_type,protocol,upstream_base_url,upstream_model,api_key_enc,
		priority,weight,input_limit,output_limit,price_version,input_price,cached_price,output_price,
		wholesale_input_micro,wholesale_cached_micro,wholesale_output_micro,auto_grant,cooldown_until,last_error,failover_count,
		provider_id,channel_group,source_kind,api_key_header,custom_headers_enc,proxy_url,timeout_ms,
		last_probe_at,last_probe_ok,last_probe_latency_ms,consecutive_failures,drained,
		processor,region,retention,enabled,created_at,updated_at
	) SELECT
		id,tenant,public_name,display_name,provider_type,protocol,upstream_base_url,upstream_model,api_key_enc,
		%s,%s,input_limit,output_limit,price_version,input_price,cached_price,output_price,
		%s,%s,%s,%s,%s,%s,%s,
		%s,%s,%s,%s,%s,%s,%s,
		%s,%s,%s,%s,%s,
		processor,region,retention,enabled,created_at,updated_at
	FROM dynamic_model_channels`,
		colOrDefault("priority", "1"),
		colOrDefault("weight", "100"),
		colOrDefault("wholesale_input_micro", "0"),
		colOrDefault("wholesale_cached_micro", "0"),
		colOrDefault("wholesale_output_micro", "0"),
		colOrDefault("auto_grant", "1"),
		colOrDefault("cooldown_until", "0"),
		colOrDefault("last_error", "''"),
		colOrDefault("failover_count", "0"),
		colOrDefault("provider_id", "''"),
		colOrDefault("channel_group", "''"),
		colOrDefault("source_kind", "''"),
		colOrDefault("api_key_header", "''"),
		colOrDefault("custom_headers_enc", "''"),
		colOrDefault("proxy_url", "''"),
		colOrDefault("timeout_ms", "30000"),
		colOrDefault("last_probe_at", "0"),
		colOrDefault("last_probe_ok", "0"),
		colOrDefault("last_probe_latency_ms", "0"),
		colOrDefault("consecutive_failures", "0"),
		colOrDefault("drained", "0"),
	)
	if _, err := tx.ExecContext(ctx, copySQL); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DROP TABLE dynamic_model_channels`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `ALTER TABLE dynamic_model_channels_ha_mig RENAME TO dynamic_model_channels`); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS dynamic_model_channels_tenant ON dynamic_model_channels(tenant, enabled, public_name, priority)`); err != nil {
		return err
	}
	return tx.Commit()
}

func (s *Server) encryptChannelKey(plain string) (string, error) {
	if plain == "" {
		return "", nil
	}
	block, err := aes.NewCipher(s.channelKey)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err = io.ReadFull(rand.Reader, nonce); err != nil {
		return "", err
	}
	sealed := gcm.Seal(nonce, nonce, []byte(plain), []byte("yue-model-channel-v1"))
	return "v1:" + base64.StdEncoding.EncodeToString(sealed), nil
}

func (s *Server) decryptChannelKey(encoded string) (string, error) {
	if encoded == "" {
		return "", nil
	}
	raw, ok := strings.CutPrefix(encoded, "v1:")
	if !ok {
		return "", errors.New("invalid channel secret format")
	}
	blob, err := base64.StdEncoding.DecodeString(raw)
	if err != nil {
		return "", err
	}
	block, err := aes.NewCipher(s.channelKey)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	if len(blob) < gcm.NonceSize() {
		return "", errors.New("truncated channel secret")
	}
	plain, err := gcm.Open(nil, blob[:gcm.NonceSize()], blob[gcm.NonceSize():], []byte("yue-model-channel-v1"))
	if err != nil {
		return "", err
	}
	return string(plain), nil
}

func maskAPIKey(key string) string {
	key = strings.TrimSpace(key)
	if key == "" {
		return ""
	}
	if len(key) <= 8 {
		return "****"
	}
	return key[:4] + "..." + key[len(key)-4:]
}

func replacePathSuffixPreservingQuery(raw, oldSuffix, newSuffix string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		s := strings.TrimRight(strings.TrimSpace(raw), "/")
		if oldSuffix != "" {
			s = strings.TrimSuffix(s, oldSuffix)
		}
		return s + newSuffix
	}
	p := strings.TrimRight(u.Path, "/")
	if oldSuffix != "" {
		p = strings.TrimSuffix(p, oldSuffix)
	}
	u.Path = p + newSuffix
	return u.String()
}

func pathWithoutQuery(raw string) string {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil {
		return strings.TrimRight(strings.TrimSpace(raw), "/")
	}
	return strings.TrimRight(u.Path, "/")
}

func deriveAnthropicEndpoint(base string) string {
	trimmed := strings.TrimSpace(base)
	if trimmed == "" {
		return ""
	}
	p := pathWithoutQuery(trimmed)
	switch {
	case strings.HasSuffix(p, "/messages"):
		return replacePathSuffixPreservingQuery(trimmed, "", "")
	case strings.HasSuffix(p, "/v1"):
		return replacePathSuffixPreservingQuery(trimmed, "", "/messages")
	default:
		return replacePathSuffixPreservingQuery(trimmed, "", "/v1/messages")
	}
}

func deriveChannelEndpoints(base, proto string) (chatURL, responsesURL string) {
	trimmed := strings.TrimSpace(base)
	if trimmed == "" {
		return "", ""
	}
	p := pathWithoutQuery(trimmed)
	switch proto {
	case "anthropic", "anthropic_messages":
		return "", ""
	case "responses", "openai_responses":
		if strings.HasSuffix(p, "/responses") {
			responsesURL = replacePathSuffixPreservingQuery(trimmed, "", "")
		} else {
			responsesURL = replacePathSuffixPreservingQuery(trimmed, "", "/responses")
		}
	case "both":
		if strings.HasSuffix(p, "/chat/completions") {
			chatURL = replacePathSuffixPreservingQuery(trimmed, "", "")
			responsesURL = replacePathSuffixPreservingQuery(trimmed, "/chat/completions", "/responses")
		} else if strings.HasSuffix(p, "/responses") {
			responsesURL = replacePathSuffixPreservingQuery(trimmed, "", "")
			chatURL = replacePathSuffixPreservingQuery(trimmed, "/responses", "/chat/completions")
		} else {
			chatURL = replacePathSuffixPreservingQuery(trimmed, "", "/chat/completions")
			responsesURL = replacePathSuffixPreservingQuery(trimmed, "", "/responses")
		}
	default: // chat_completions, auto
		if strings.HasSuffix(p, "/chat/completions") {
			chatURL = replacePathSuffixPreservingQuery(trimmed, "", "")
		} else if strings.HasSuffix(p, "/responses") {
			chatURL = replacePathSuffixPreservingQuery(trimmed, "/responses", "/chat/completions")
		} else if strings.HasSuffix(p, "/messages") {
			chatURL = replacePathSuffixPreservingQuery(trimmed, "/messages", "/chat/completions")
		} else {
			chatURL = replacePathSuffixPreservingQuery(trimmed, "", "/chat/completions")
		}
	}
	return chatURL, responsesURL
}

func applyChannelAuthAndHeaders(req *http.Request, apiKey, apiKeyHeader string, customHeaders map[string]string, isAnthropic bool) {
	if req == nil {
		return
	}
	if apiKey != "" {
		switch strings.ToLower(strings.TrimSpace(apiKeyHeader)) {
		case "none":
		case "api-key":
			req.Header.Set("api-key", apiKey)
		case "x-api-key":
			req.Header.Set("x-api-key", apiKey)
		case "bearer", "authorization":
			req.Header.Set("Authorization", "Bearer "+apiKey)
		default:
			if isAnthropic {
				req.Header.Set("x-api-key", apiKey)
				req.Header.Set("Authorization", "Bearer "+apiKey)
			} else {
				req.Header.Set("Authorization", "Bearer "+apiKey)
			}
		}
	}
	for k, v := range customHeaders {
		tk := strings.TrimSpace(k)
		if tk == "" {
			continue
		}
		lower := strings.ToLower(tk)
		if lower == "host" || lower == "content-length" || lower == "transfer-encoding" {
			continue
		}
		req.Header.Set(tk, v)
	}
}

func deriveChannelAllEndpoints(base, proto, provider string) (chatURL, responsesURL, anthropicURL string) {
	if proto == "anthropic" || proto == "anthropic_messages" || (proto == "auto" && (provider == "anthropic" || provider == "claude")) {
		return "", "", deriveAnthropicEndpoint(base)
	}
	if proto == "auto" && (provider == "sub2api" || provider == "openai") {
		chatURL, responsesURL = deriveChannelEndpoints(base, "both")
		return chatURL, responsesURL, ""
	}
	chatURL, responsesURL = deriveChannelEndpoints(base, proto)
	return chatURL, responsesURL, ""
}

func normalizedURLOrigin(raw string) (string, bool) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.User != nil || u.Fragment != "" {
		return "", false
	}
	host := cleanOutboundHost(u.Hostname())
	if host == "" || strings.HasSuffix(u.Host, ":") {
		return "", false
	}
	if strings.Contains(host, ":") {
		ip, err := netip.ParseAddr(host)
		if err != nil || !strings.HasPrefix(u.Host, "[") {
			return "", false
		}
		host = ip.String()
	}
	scheme := strings.ToLower(u.Scheme)
	var defaultPort string
	switch scheme {
	case "http":
		defaultPort = "80"
	case "https":
		defaultPort = "443"
	case "socks5", "socks5h":
		defaultPort = "1080"
	default:
		return "", false
	}
	port := u.Port()
	if port == "" {
		port = defaultPort
	}
	n, err := strconv.ParseUint(port, 10, 16)
	if err != nil || n == 0 {
		return "", false
	}
	return scheme + "://" + net.JoinHostPort(host, strconv.Itoa(int(n))), true
}

func sameNormalizedOrigin(a, b string) bool {
	x, ok := normalizedURLOrigin(a)
	y, valid := normalizedURLOrigin(b)
	return ok && valid && x == y
}

func normalizedProxyKey(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	origin, ok := normalizedURLOrigin(raw)
	if !ok {
		return raw
	}
	u, _ := url.Parse(raw)
	key := origin + u.EscapedPath()
	if u.RawQuery != "" || u.ForceQuery {
		key += "?" + u.RawQuery
	}
	return key
}

func sameChannelDestination(base, proxy, storedBase, storedProxy string) bool {
	return sameNormalizedOrigin(base, storedBase) && normalizedProxyKey(proxy) == normalizedProxyKey(storedProxy)
}

// Check the complete destination before decrypting either stored credential.
func (s *Server) resolveChannelCredentials(ctx context.Context, tenant, id, base, proxy, key string, header *string, headers *map[string]string, probe bool) (string, error) {
	key = strings.TrimSpace(key)
	if id == "" {
		return key, nil
	}
	if !validUUID(id) {
		return "", invalid
	}
	var storedBase, storedProxy, keyEnc, keyHeader, headersEnc string
	err := s.DB.QueryRowContext(ctx, `SELECT upstream_base_url,proxy_url,api_key_enc,api_key_header,custom_headers_enc
		FROM dynamic_model_channels WHERE id=$1 AND tenant=$2`, id, tenant).Scan(&storedBase, &storedProxy, &keyEnc, &keyHeader, &headersEnc)
	if errors.Is(err, sql.ErrNoRows) {
		return "", notFound
	}
	if err != nil {
		return "", err
	}
	if !sameChannelDestination(base, proxy, storedBase, storedProxy) {
		if (key == "" && (probe || keyEnc != "")) || (len(*headers) == 0 && headersEnc != "") {
			return "", fault{400, "SECRET_DESTINATION_MISMATCH", "修改上游地址或代理地址时禁止复用已保存密钥或自定义请求头，请重新输入凭证"}
		}
		return key, nil
	}
	if *header == "" {
		*header = keyHeader
	}
	if len(*headers) == 0 && headersEnc != "" {
		*headers = s.decryptCustomHeaders(headersEnc)
	}
	if key == "" && keyEnc != "" {
		return s.decryptChannelKey(keyEnc)
	}
	return key, nil
}

func requireSecretRotation(reuseKey, reuseHeaders bool) error {
	if reuseKey {
		return fault{400, "SECRET_ROTATION_REQUIRED", "修改上游地址或代理地址时须重新提供 API Key 或设置 clear_api_key=true"}
	}
	if reuseHeaders {
		return fault{400, "SECRET_ROTATION_REQUIRED", "修改上游地址或代理地址时须重新提供自定义请求头或设置 clear_custom_headers=true"}
	}
	return nil
}

// Check field presence before decoding so false, null and zero cannot bypass RBAC.
func decodeOperationalPatch(w http.ResponseWriter, r *http.Request, i Identity, dst any, allowed ...string) error {
	if i.Admin() {
		return decode(w, r, dst)
	}
	if r.URL.Query().Has("clear_proxy") {
		return denied
	}
	var raw json.RawMessage
	if err := decode(w, r, &raw); err != nil {
		return err
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return invalid
	}
	for name := range fields {
		if !slices.Contains(allowed, name) {
			return denied
		}
	}
	if json.Unmarshal(raw, dst) != nil {
		return invalid
	}
	return nil
}

func (s *Server) validChannelURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	allowLAN := s.Config.SelfHosted || s.Config.AllowLANHTTP
	if err := ValidateOutboundURL(trimmed, allowLAN); err != nil {
		return "", fault{400, "INVALID_UPSTREAM_URL", "模型服务地址无效或被安全策略拦截（须使用 HTTPS 且禁止云元数据/保留地址；自部署模式支持内网或本机 HTTP）"}
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return "", fault{400, "INVALID_UPSTREAM_URL", "请输入有效的模型服务地址（如 https://dashscope.aliyuncs.com/compatible-mode/v1）"}
	}
	if u.RawQuery == "" {
		return strings.TrimRight(trimmed, "/"), nil
	}
	u.Path = strings.TrimRight(u.Path, "/")
	return u.String(), nil
}

func pickRateString(strA, strB string, micro *int64) (string, int64, error) {
	s := strings.TrimSpace(strA)
	if s == "" {
		s = strings.TrimSpace(strB)
	}
	if s != "" {
		m, err := cnyPer1MToMicro(s)
		if err != nil {
			return "", 0, err
		}
		return s, m, nil
	}
	if micro != nil {
		if *micro < 0 {
			return "", 0, errors.New("negative micro price")
		}
		return microToCNYPer1M(*micro), *micro, nil
	}
	return "", 0, nil
}

func normalizeChannelInput(s *Server, in *modelChannelInput, creating bool) (wholesaleIn, wholesaleCa, wholesaleOut int64, err error) {
	in.PublicName = strings.TrimSpace(in.PublicName)
	in.DisplayName = strings.TrimSpace(in.DisplayName)
	in.ProviderType = strings.ToLower(strings.TrimSpace(in.ProviderType))
	if in.ProviderType == "" {
		in.ProviderType = strings.ToLower(strings.TrimSpace(in.Provider))
	}
	in.Protocol = strings.ToLower(strings.TrimSpace(in.Protocol))
	if strings.TrimSpace(in.UpstreamBaseURL) == "" {
		in.UpstreamBaseURL = strings.TrimSpace(in.UpstreamURL)
	}
	in.UpstreamModel = strings.TrimSpace(in.UpstreamModel)
	in.PriceVersion = strings.TrimSpace(in.PriceVersion)
	in.Processor = strings.TrimSpace(in.Processor)
	in.Region = strings.TrimSpace(in.Region)
	in.Retention = strings.TrimSpace(in.Retention)
	in.ProviderID = strings.TrimSpace(in.ProviderID)
	in.ChannelGroup = strings.TrimSpace(in.ChannelGroup)
	if len(in.ChannelGroup) > 80 {
		return 0, 0, 0, fault{400, "INVALID_REQUEST", "渠道分组名称不能超过 80 字符"}
	}
	if in.ProviderID != "" && !validUUID(in.ProviderID) {
		return 0, 0, 0, fault{400, "INVALID_REQUEST", "关联的模型服务商 ID 无效"}
	}
	if strings.TrimSpace(in.APIKeyHeader) != "" {
		in.APIKeyHeader, err = normalizeAuthMode(in.APIKeyHeader, in.ProviderType)
		if err != nil {
			return 0, 0, 0, err
		}
	}
	if err := validateCustomHeadersMap(in.CustomHeaders); err != nil {
		return 0, 0, 0, err
	}
	in.ProxyURL, err = validateProxyURL(in.ProxyURL, s.Config.SelfHosted || s.Config.AllowLANHTTP)
	if err != nil {
		return 0, 0, 0, err
	}
	if in.TimeoutMS != nil {
		if *in.TimeoutMS < 1000 || *in.TimeoutMS > 600000 {
			return 0, 0, 0, fault{400, "INVALID_REQUEST", "超时时间须在 1000..600000 毫秒之间"}
		}
	}

	if !modelNamePattern.MatchString(in.PublicName) {
		return 0, 0, 0, fault{400, "INVALID_MODEL_NAME", "对外模型标识仅支持字母、数字及 . _ : / -，长度不超过 128"}
	}
	if in.DisplayName == "" {
		in.DisplayName = in.PublicName
	}
	if !validSkillText(in.DisplayName, 128) {
		return 0, 0, 0, fault{400, "INVALID_REQUEST", "显示名称无效"}
	}
	if in.ProviderType == "" {
		in.ProviderType = "openai_compatible"
	}
	if !providerSlugRegex.MatchString(in.ProviderType) {
		return 0, 0, 0, fault{400, "INVALID_REQUEST", "不支持的模型渠道类型"}
	}
	switch in.Protocol {
	case "":
		if in.ProviderType == "anthropic" || in.ProviderType == "claude" {
			in.Protocol = "anthropic"
		} else {
			in.Protocol = "chat_completions"
		}
	case "openai_chat":
		in.Protocol = "chat_completions"
	case "openai_responses":
		in.Protocol = "responses"
	case "anthropic_messages":
		in.Protocol = "anthropic"
	case "chat_completions", "responses", "both", "anthropic", "auto":
	default:
		return 0, 0, 0, fault{400, "INVALID_REQUEST", "协议仅支持 chat_completions、responses、both、anthropic 或 auto"}
	}
	in.UpstreamBaseURL, err = s.validChannelURL(in.UpstreamBaseURL)
	if err != nil {
		return 0, 0, 0, err
	}
	in.SourceKind = inferSourceKind(in.ProviderType, in.UpstreamBaseURL, in.SourceKind)
	if in.UpstreamModel == "" {
		in.UpstreamModel = in.PublicName
	}
	if !modelNamePattern.MatchString(in.UpstreamModel) {
		return 0, 0, 0, fault{400, "INVALID_MODEL_NAME", "上游模型名称无效"}
	}
	if in.InputLimit == 0 && creating {
		in.InputLimit = 128000
	}
	if in.OutputLimit == 0 && creating {
		in.OutputLimit = 8192
	}
	if in.InputLimit < 1 || in.InputLimit > 2_000_000 || in.OutputLimit < 1 || in.OutputLimit > 256_000 {
		return 0, 0, 0, fault{400, "INVALID_REQUEST", "输入/输出 Token 上限超出合理范围"}
	}
	if in.Priority != nil && (*in.Priority < 1 || *in.Priority > 1000) {
		return 0, 0, 0, fault{400, "INVALID_REQUEST", "主备优先级须在 1..1000 之间"}
	}
	if in.Weight != nil && (*in.Weight < 1 || *in.Weight > 10000) {
		return 0, 0, 0, fault{400, "INVALID_REQUEST", "负载均衡权重须在 1..10000 之间"}
	}
	if in.PriceVersion == "" {
		in.PriceVersion = "byok-v1"
	}
	if !bounded(in.PriceVersion, 128) {
		return 0, 0, 0, fault{400, "INVALID_REQUEST", "价格版本标识无效"}
	}

	// Wire retail_discount / wholesale_discount against official catalog pricing when explicit prices are omitted.
	if in.RetailDiscount != nil && *in.RetailDiscount >= 0 {
		if preset, ok := matchCatalogModel(in.UpstreamModel); ok || func() bool { preset, ok = matchCatalogModel(in.PublicName); return ok }() {
			if strings.TrimSpace(in.InputPrice) == "" && strings.TrimSpace(in.InputPrice1M) == "" && in.InputPriceMicro == nil {
				v := floatCNYToMicro(preset.OfficialInputCNY1M, *in.RetailDiscount)
				in.InputPriceMicro = &v
			}
			if strings.TrimSpace(in.CachedPrice) == "" && strings.TrimSpace(in.CachedPrice1M) == "" && in.CachedMicro == nil {
				v := floatCNYToMicro(preset.OfficialCachedCNY1M, *in.RetailDiscount)
				in.CachedMicro = &v
			}
			if strings.TrimSpace(in.OutputPrice) == "" && strings.TrimSpace(in.OutputPrice1M) == "" && in.OutputMicro == nil {
				v := floatCNYToMicro(preset.OfficialOutputCNY1M, *in.RetailDiscount)
				in.OutputMicro = &v
			}
		}
	}
	if in.WholDiscount != nil && *in.WholDiscount >= 0 {
		if preset, ok := matchCatalogModel(in.UpstreamModel); ok || func() bool { preset, ok = matchCatalogModel(in.PublicName); return ok }() {
			if strings.TrimSpace(in.WholesaleIn1M) == "" && strings.TrimSpace(in.WholesaleInM) == "" && in.WholesaleInMic == nil {
				v := floatCNYToMicro(preset.OfficialInputCNY1M, *in.WholDiscount)
				in.WholesaleInMic = &v
			}
			if strings.TrimSpace(in.WholesaleCa1M) == "" && strings.TrimSpace(in.WholesaleCaM) == "" && in.WholesaleCaMic == nil {
				v := floatCNYToMicro(preset.OfficialCachedCNY1M, *in.WholDiscount)
				in.WholesaleCaMic = &v
			}
			if strings.TrimSpace(in.WholesaleOut1M) == "" && strings.TrimSpace(in.WholesaleOutM) == "" && in.WholesaleOutMic == nil {
				v := floatCNYToMicro(preset.OfficialOutputCNY1M, *in.WholDiscount)
				in.WholesaleOutMic = &v
			}
		}
	}

	inRate, _, err := pickRateString(in.InputPrice, in.InputPrice1M, in.InputPriceMicro)
	if err != nil {
		return 0, 0, 0, fault{400, "INVALID_PRICE", "输入费率格式无效"}
	}
	caRate, _, err := pickRateString(in.CachedPrice, in.CachedPrice1M, in.CachedMicro)
	if err != nil {
		return 0, 0, 0, fault{400, "INVALID_PRICE", "缓存费率格式无效"}
	}
	outRate, _, err := pickRateString(in.OutputPrice, in.OutputPrice1M, in.OutputMicro)
	if err != nil {
		return 0, 0, 0, fault{400, "INVALID_PRICE", "输出费率格式无效"}
	}
	if inRate == "" {
		inRate = "0.00"
	}
	if caRate == "" {
		caRate = "0.00"
	}
	if outRate == "" {
		outRate = "0.00"
	}
	in.InputPrice, in.CachedPrice, in.OutputPrice = inRate, caRate, outRate

	price := ledger.Price{ID: in.PriceVersion, Input: in.InputPrice, Cached: in.CachedPrice, Output: in.OutputPrice}
	if err := validateRoutePrice(modelRoute{InputLimit: in.InputLimit, OutputLimit: in.OutputLimit}, price); err != nil {
		return 0, 0, 0, fault{400, "INVALID_PRICE", "费率须为每百万 Token 的非负人民币数值（如 0.00、2.50）"}
	}

	_, wholesaleIn, err = pickRateString(in.WholesaleIn1M, in.WholesaleInM, in.WholesaleInMic)
	if err != nil {
		return 0, 0, 0, fault{400, "INVALID_PRICE", "采购输入成本格式无效"}
	}
	_, wholesaleCa, err = pickRateString(in.WholesaleCa1M, in.WholesaleCaM, in.WholesaleCaMic)
	if err != nil {
		return 0, 0, 0, fault{400, "INVALID_PRICE", "采购缓存成本格式无效"}
	}
	_, wholesaleOut, err = pickRateString(in.WholesaleOut1M, in.WholesaleOutM, in.WholesaleOutMic)
	if err != nil {
		return 0, 0, 0, fault{400, "INVALID_PRICE", "采购输出成本格式无效"}
	}

	proc := ModelProcessing{Processor: in.Processor, Region: in.Region, Retention: in.Retention}
	if !proc.valid() {
		return 0, 0, 0, fault{400, "INVALID_REQUEST", "数据处理说明包含非法字符或超长"}
	}
	if len(in.APIKey) > 1024 {
		return 0, 0, 0, fault{400, "INVALID_REQUEST", "API Key 长度超出限制"}
	}
	return wholesaleIn, wholesaleCa, wholesaleOut, nil
}

func channelCircuitState(enabled, drained bool, cooldownUntil, consecutiveFailures, nowUnix int64) string {
	if !enabled {
		return "disabled"
	}
	if drained {
		return "draining"
	}
	if cooldownUntil > nowUnix {
		return "open"
	}
	if cooldownUntil > 0 || consecutiveFailures > 0 {
		return "half_open"
	}
	return "closed"
}

func buildChannelView(s *Server, item modelChannelView, keyEnc string, enabledInt, autoGrantInt int, created, updated, nowUnix int64) modelChannelView {
	item.ProxyURL = redactProxyURL(item.ProxyURL)
	item.ModelID = makeModelID(item.PublicName)
	item.Provider = item.ProviderType
	item.UpstreamURL = item.UpstreamBaseURL
	item.Enabled = enabledInt != 0
	item.AutoGrant = autoGrantInt != 0
	if item.Priority < 1 {
		item.Priority = 1
	}
	if item.Weight < 1 {
		item.Weight = 100
	}
	if item.TimeoutMS <= 0 {
		item.TimeoutMS = defaultChannelTimeoutMS
	}
	item.SourceKind = inferSourceKind(item.ProviderType, item.UpstreamBaseURL, item.SourceKind)
	item.SourceLabel = sourceKindDisplayLabel(item.ProviderType, item.SourceKind)
	item.InputPrice1M = item.InputPrice
	item.CachedPrice1M = item.CachedPrice
	item.OutputPrice1M = item.OutputPrice
	item.InputPriceMicro, _ = cnyPer1MToMicro(item.InputPrice)
	item.CachedPriceMicro, _ = cnyPer1MToMicro(item.CachedPrice)
	item.OutputPriceMicro, _ = cnyPer1MToMicro(item.OutputPrice)
	item.WholesaleInput1M = microToCNYPer1M(item.WholesaleInputMicro)
	item.WholesaleCached1M = microToCNYPer1M(item.WholesaleCachedMicro)
	item.WholesaleOutput1M = microToCNYPer1M(item.WholesaleOutputMicro)
	item.CircuitState = channelCircuitState(item.Enabled, item.Drained, item.CooldownUntil, item.ConsecutiveFailures, nowUnix)
	item.Healthy = item.CircuitState == "closed"
	item.CreatedAt = at(created)
	item.UpdatedAt = at(updated)
	if keyEnc != "" {
		item.HasAPIKey = true
		if plain, decErr := s.decryptChannelKey(keyEnc); decErr == nil {
			masked := maskAPIKey(plain)
			item.APIKeyHint = masked
			item.APIKeyMasked = masked
		}
	}
	return item
}

func (s *Server) queryChannelCandidates(ctx context.Context, db queryer, tenant, filterModel string) ([]channelCandidate, error) {
	if tenant == "" {
		return nil, nil
	}
	if _, inTx := db.(*sql.Tx); !inTx {
		if err := s.ensureChannelHAMigrated(ctx); err != nil {
			return nil, err
		}
	}
	type rowsQueryer interface {
		QueryContext(context.Context, string, ...any) (*sql.Rows, error)
	}
	rq, ok := db.(rowsQueryer)
	if !ok {
		rq = s.DB
	}
	query := `SELECT id,public_name,display_name,provider_type,protocol,upstream_base_url,upstream_model,api_key_enc,
		priority,weight,input_limit,output_limit,price_version,input_price,cached_price,output_price,
		wholesale_input_micro,wholesale_cached_micro,wholesale_output_micro,auto_grant,cooldown_until,last_error,failover_count,
		provider_id,channel_group,source_kind,api_key_header,custom_headers_enc,proxy_url,timeout_ms,consecutive_failures,drained,
		processor,region,retention,created_at
		FROM dynamic_model_channels WHERE tenant=$1 AND enabled=1`
	args := []any{tenant}
	if filterModel != "" {
		query += ` AND public_name=$2`
		args = append(args, filterModel)
	}
	query += ` ORDER BY public_name ASC, priority ASC, created_at ASC, id ASC`

	rows, err := rq.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var all []channelCandidate
	for rows.Next() {
		var id, name, display, provType, proto, base, upModel, keyEnc, pv, ip, cp, op, lastErr, proc, reg, ret string
		var providerID, chGroup, srcKind, keyHeader, headersEnc, proxyURL string
		var prio, weight, inLim, outLim, whIn, whCa, whOut, cooldown, failovers, timeoutMS, consecFail, created int64
		var autoGrantInt, drainedInt int
		if err := rows.Scan(&id, &name, &display, &provType, &proto, &base, &upModel, &keyEnc,
			&prio, &weight, &inLim, &outLim, &pv, &ip, &cp, &op,
			&whIn, &whCa, &whOut, &autoGrantInt, &cooldown, &lastErr, &failovers,
			&providerID, &chGroup, &srcKind, &keyHeader, &headersEnc, &proxyURL, &timeoutMS, &consecFail, &drainedInt,
			&proc, &reg, &ret, &created); err != nil {
			return nil, err
		}
		if _, vErr := s.validChannelURL(base); vErr != nil {
			continue
		}
		key, err := s.decryptChannelKey(keyEnc)
		if err != nil {
			continue
		}
		if prio < 1 {
			prio = 1
		}
		if weight < 1 {
			weight = 100
		}
		if timeoutMS <= 0 {
			timeoutMS = defaultChannelTimeoutMS
		}
		srcKind = inferSourceKind(provType, base, srcKind)
		chatURL, respURL, anthURL := deriveChannelAllEndpoints(base, proto, provType)
		all = append(all, channelCandidate{
			Route: modelRoute{
				Processing:    ModelProcessing{Processor: proc, Region: reg, Retention: ret},
				Name:          name,
				Display:       display,
				Responses:     respURL,
				ChatURL:       chatURL,
				UpstreamModel: upModel,
				Protocol:      proto,
				Key:           key,
				InputLimit:    inLim,
				OutputLimit:   outLim,
				Price:         ledger.Price{ID: pv, Input: ip, Cached: cp, Output: op},
				Effective:     at(created),
				Dynamic:       true,
			},
			ChannelID:            id,
			ProviderID:           providerID,
			ProviderType:         provType,
			ChannelGroup:         chGroup,
			SourceKind:           srcKind,
			APIKeyHeader:         keyHeader,
			CustomHeaders:        s.decryptCustomHeaders(headersEnc),
			ProxyURL:             proxyURL,
			TimeoutMS:            timeoutMS,
			BaseURL:              base,
			AnthropicURL:         anthURL,
			Priority:             prio,
			Weight:               weight,
			WholesaleInputMicro:  whIn,
			WholesaleCachedMicro: whCa,
			WholesaleOutputMicro: whOut,
			AutoGrant:            autoGrantInt != 0,
			CooldownUntil:        cooldown,
			ConsecutiveFailures:  consecFail,
			Drained:              drainedInt != 0,
			LastError:            lastErr,
			FailoverCount:        failovers,
		})
	}
	return all, rows.Err()
}

func weightedShuffleTier(tier []channelCandidate) []channelCandidate {
	if len(tier) <= 1 {
		return tier
	}
	remaining := slices.Clone(tier)
	ordered := make([]channelCandidate, 0, len(tier))
	for len(remaining) > 0 {
		var total int64
		for _, c := range remaining {
			w := c.Weight
			if w < 1 {
				w = 1
			}
			total += w
		}
		pick := mrand.Int64N(total)
		chosen := 0
		var acc int64
		for idx, c := range remaining {
			w := c.Weight
			if w < 1 {
				w = 1
			}
			acc += w
			if pick < acc {
				chosen = idx
				break
			}
		}
		ordered = append(ordered, remaining[chosen])
		remaining = slices.Delete(remaining, chosen, chosen+1)
	}
	return ordered
}

// orderCandidatesByHealthAndPriority places healthy non-drained channels (cooldown_until <= now)
// first grouped by ascending priority (with weighted random order within equal priority),
// followed by cooling-down non-drained channels as last-resort half-open recovery probes.
func orderCandidatesByHealthAndPriority(items []channelCandidate, nowUnix int64) []channelCandidate {
	return orderCandidatesByHealthAndPriorityWithSticky(items, nowUnix, "")
}

func orderCandidatesByHealthAndPriorityWithSticky(items []channelCandidate, nowUnix int64, stickyChannelID string) []channelCandidate {
	var healthy, cooling []channelCandidate
	for _, c := range items {
		if c.Drained {
			continue
		}
		if c.CooldownUntil <= nowUnix {
			healthy = append(healthy, c)
		} else {
			cooling = append(cooling, c)
		}
	}
	if len(healthy) == 0 && len(cooling) == 0 {
		return nil
	}
	sortAndWeight := func(group []channelCandidate) []channelCandidate {
		if len(group) <= 1 {
			return group
		}
		slices.SortFunc(group, func(a, b channelCandidate) int {
			if a.Priority != b.Priority {
				if a.Priority < b.Priority {
					return -1
				}
				return 1
			}
			return strings.Compare(a.ChannelID, b.ChannelID)
		})
		var out []channelCandidate
		for start := 0; start < len(group); {
			end := start + 1
			for end < len(group) && group[end].Priority == group[start].Priority {
				end++
			}
			tier := group[start:end]
			if stickyChannelID != "" && len(tier) > 1 {
				stickyIdx := -1
				for i, c := range tier {
					if c.ChannelID == stickyChannelID {
						stickyIdx = i
						break
					}
				}
				if stickyIdx >= 0 {
					out = append(out, tier[stickyIdx])
					rest := make([]channelCandidate, 0, len(tier)-1)
					for i, c := range tier {
						if i != stickyIdx {
							rest = append(rest, c)
						}
					}
					out = append(out, weightedShuffleTier(rest)...)
					start = end
					continue
				}
			}
			out = append(out, weightedShuffleTier(tier)...)
			start = end
		}
		return out
	}
	slices.SortFunc(cooling, func(a, b channelCandidate) int {
		if a.CooldownUntil != b.CooldownUntil {
			if a.CooldownUntil < b.CooldownUntil {
				return -1
			}
			return 1
		}
		if a.Priority < b.Priority {
			return -1
		}
		if a.Priority > b.Priority {
			return 1
		}
		return 0
	})
	return append(sortAndWeight(healthy), cooling...)
}

func (s *Server) resolveChannelCandidates(ctx context.Context, db queryer, tenant, name string) ([]channelCandidate, bool, error) {
	return s.resolveChannelCandidatesWithAffinity(ctx, db, tenant, name, "")
}

func (s *Server) resolveChannelCandidatesWithAffinity(ctx context.Context, db queryer, tenant, name, affinityKey string) ([]channelCandidate, bool, error) {
	if route, ok := s.modelRoute(name); ok {
		return []channelCandidate{{Route: route, Priority: 1, Weight: 100}}, true, nil
	}
	if tenant == "" || name == "" {
		return nil, false, nil
	}
	raw, err := s.queryChannelCandidates(ctx, db, tenant, name)
	if err != nil {
		return nil, false, err
	}
	if len(raw) == 0 {
		return nil, false, nil
	}
	nowUnix := time.Now().Unix()
	stickyID := s.opsRuntime.GetStickyChannel(affinityKey, nowUnix)
	guardCfg, err := s.readTenantGuardrails(ctx, db, tenant)
	if err != nil {
		return nil, false, err
	}
	if !guardCfg.AllowProxyFailover {
		// Classify the highest-priority tier before cooldown or sticky routing
		// can move a proxy to the front of the queue.
		minPriority := int64(0)
		protected, found := false, false
		for _, c := range raw {
			if c.Drained {
				continue
			}
			if !found || c.Priority < minPriority {
				minPriority, protected, found = c.Priority, false, true
			}
			if c.Priority == minPriority {
				source := inferSourceKind(c.ProviderType, c.BaseURL, c.SourceKind)
				protected = protected || source == "local" || source == "official"
			}
		}
		if protected {
			raw = slices.DeleteFunc(raw, func(c channelCandidate) bool {
				proxy := inferSourceKind(c.ProviderType, c.BaseURL, c.SourceKind) == "proxy"
				if proxy && c.ChannelID == stickyID {
					stickyID = ""
				}
				return proxy
			})
		}
	}
	ordered := orderCandidatesByHealthAndPriorityWithSticky(raw, nowUnix, stickyID)
	if len(ordered) == 0 {
		// All enabled channels are currently drained.
		return nil, true, nil
	}
	return ordered, true, nil
}

func (s *Server) tenantDynamicRoutes(ctx context.Context, db queryer, tenant string) ([]modelRoute, error) {
	cands, err := s.queryChannelCandidates(ctx, db, tenant, "")
	if err != nil {
		return nil, err
	}
	nowUnix := time.Now().Unix()
	byName := map[string][]channelCandidate{}
	var names []string
	for _, c := range cands {
		if _, exists := byName[c.Route.Name]; !exists {
			names = append(names, c.Route.Name)
		}
		byName[c.Route.Name] = append(byName[c.Route.Name], c)
	}
	slices.Sort(names)
	list := make([]modelRoute, 0, len(names))
	for _, name := range names {
		ordered := orderCandidatesByHealthAndPriority(byName[name], nowUnix)
		if len(ordered) > 0 {
			list = append(list, ordered[0].Route)
		}
	}
	return list, nil
}

func (s *Server) registeredModelsForTenant(ctx context.Context, db queryer, tenant string) ([]modelRoute, error) {
	base := s.registeredModels()
	dyn, err := s.tenantDynamicRoutes(ctx, db, tenant)
	if err != nil {
		return nil, err
	}
	if len(dyn) == 0 {
		return base, nil
	}
	seen := make(map[string]bool, len(base)+len(dyn))
	merged := make([]modelRoute, 0, len(base)+len(dyn))
	for _, r := range base {
		seen[r.Name] = true
		merged = append(merged, r)
	}
	for _, r := range dyn {
		if !seen[r.Name] {
			seen[r.Name] = true
			merged = append(merged, r)
		}
	}
	slices.SortFunc(merged, func(a, b modelRoute) int { return strings.Compare(a.Name, b.Name) })
	return merged, nil
}

func (s *Server) resolveModelRoute(ctx context.Context, db queryer, tenant, name string) (modelRoute, bool, error) {
	cands, known, err := s.resolveChannelCandidates(ctx, db, tenant, name)
	if err != nil || !known || len(cands) == 0 {
		return modelRoute{}, false, err
	}
	return cands[0].Route, true, nil
}

func (s *Server) hasConfiguredModels(ctx context.Context) bool {
	if s.Config.Demo || s.Config.Upstream != "" || len(s.modelRoutes) > 0 {
		return true
	}
	var count int
	if err := s.DB.QueryRowContext(ctx, "SELECT COUNT(*) FROM dynamic_model_channels WHERE enabled=1").Scan(&count); err == nil && count > 0 {
		return true
	}
	return false
}

func isChannelFailoverError(err error, statusCode int, hasNextBackup bool) bool {
	if err != nil {
		return !errors.Is(err, context.Canceled)
	}
	if statusCode == 408 || statusCode == 429 || statusCode >= 500 {
		return true
	}
	if hasNextBackup && (statusCode == 401 || statusCode == 403 || statusCode == 404) {
		return true
	}
	return false
}

func (s *Server) recordChannelFailover(ctx context.Context, tenant string, failed channelCandidate, nextBackupID, errDetail string, loc *time.Location) {
	s.recordChannelFailoverWithMeta(ctx, tenant, failed, nextBackupID, 0, "", errDetail, 0, loc)
}

func (s *Server) recordChannelFailoverWithMeta(ctx context.Context, tenant string, failed channelCandidate, nextBackupID string, statusCode int, retryAfter, errDetail string, latencyMS int64, loc *time.Location) {
	if failed.ChannelID == "" || tenant == "" {
		return
	}
	_ = s.ensureChannelHAMigrated(ctx)
	now := time.Now()
	nextConsec := failed.ConsecutiveFailures + 1
	if nextConsec < 1 {
		nextConsec = 1
	}
	backoffSec := computeAdaptiveCooldownSeconds(statusCode, retryAfter, nextConsec)
	cooldownUntil := now.Unix() + backoffSec
	cleanErr := sanitizeUpstreamDiagnosticWithSecrets(errDetail, collectChannelSecrets(failed.Route.Key, failed.CustomHeaders, failed.ProxyURL)...)
	_, _ = s.DB.ExecContext(ctx, `UPDATE dynamic_model_channels
		SET cooldown_until=$1, last_error=$2, failover_count=failover_count+1, consecutive_failures=consecutive_failures+1, updated_at=$3
		WHERE id=$4 AND tenant=$5`, cooldownUntil, cleanErr, now.Unix(), failed.ChannelID, tenant)

	errCode := classifyGatewayErrorCode(nil, statusCode)
	if errCode == "" {
		errCode = "UPSTREAM_ERROR"
	}
	s.opsRuntime.RecordFailure(failed.ChannelID, statusCode, errCode, latencyMS)

	evType := "circuit_trip"
	if nextBackupID != "" {
		evType = "failover"
	}
	s.recordChannelEvent(ctx, tenant, failed.ChannelID, failed.Route.Name, evType, statusCode, errCode, cleanErr, nextBackupID, latencyMS)

	if loc == nil {
		loc = time.UTC
	}
	day := now.In(loc).Format("2006-01-02")
	_, _ = s.DB.ExecContext(ctx, `INSERT INTO channel_usage_daily(tenant,channel_id,public_name,day,failovers)
		VALUES($1,$2,$3,$4,1)
		ON CONFLICT(tenant,channel_id,day) DO UPDATE SET
			public_name=excluded.public_name,
			failovers=channel_usage_daily.failovers+1`,
		tenant, failed.ChannelID, failed.Route.Name, day)

	if OnChannelFailover != nil && nextBackupID != "" {
		go OnChannelFailover(s, tenant, failed.Route.Name, failed.ChannelID, nextBackupID, cleanErr)
	}
}

func (s *Server) recordChannelSuccess(ctx context.Context, tenant string, winner channelCandidate, u ledger.Usage, retailMicro int64, loc *time.Location) int64 {
	return s.recordChannelSuccessWithMeta(ctx, tenant, winner, u, retailMicro, 0, 0, loc)
}

func (s *Server) recordChannelSuccessWithMeta(ctx context.Context, tenant string, winner channelCandidate, u ledger.Usage, retailMicro, latencyMS, ttftMS int64, loc *time.Location) int64 {
	if winner.ChannelID == "" || tenant == "" {
		return 0
	}
	_ = s.ensureChannelHAMigrated(ctx)
	now := time.Now()
	if winner.CooldownUntil > 0 || winner.ConsecutiveFailures > 0 {
		_, _ = s.DB.ExecContext(ctx, `UPDATE dynamic_model_channels SET cooldown_until=0, consecutive_failures=0, last_error='', updated_at=$1 WHERE id=$2 AND tenant=$3`, now.Unix(), winner.ChannelID, tenant)
		s.recordChannelEvent(ctx, tenant, winner.ChannelID, winner.Route.Name, "recovered", 200, "", "渠道已恢复正常响应", "", latencyMS)
	}
	s.opsRuntime.RecordSuccess(winner.ChannelID, u.Input+u.Output, latencyMS, ttftMS)

	wholesalePrice := ledger.Price{
		ID:     "wholesale",
		Input:  microToCNYPer1M(winner.WholesaleInputMicro),
		Cached: microToCNYPer1M(winner.WholesaleCachedMicro),
		Output: microToCNYPer1M(winner.WholesaleOutputMicro),
	}
	wholesaleMicro, _ := wholesalePrice.Charge(u, false)
	if loc == nil {
		loc = time.UTC
	}
	day := now.In(loc).Format("2006-01-02")
	_, _ = s.DB.ExecContext(ctx, `INSERT INTO channel_usage_daily(tenant,channel_id,public_name,day,requests,input_tokens,cached_tokens,output_tokens,retail_micro,wholesale_micro)
		VALUES($1,$2,$3,$4,1,$5,$6,$7,$8,$9)
		ON CONFLICT(tenant,channel_id,day) DO UPDATE SET
			public_name=excluded.public_name,
			requests=channel_usage_daily.requests+1,
			input_tokens=channel_usage_daily.input_tokens+excluded.input_tokens,
			cached_tokens=channel_usage_daily.cached_tokens+excluded.cached_tokens,
			output_tokens=channel_usage_daily.output_tokens+excluded.output_tokens,
			retail_micro=channel_usage_daily.retail_micro+excluded.retail_micro,
			wholesale_micro=channel_usage_daily.wholesale_micro+excluded.wholesale_micro`,
		tenant, winner.ChannelID, winner.Route.Name, day, u.Input, u.Cached, u.Output, retailMicro, wholesaleMicro)
	return wholesaleMicro
}

func clearDynamicRoutePauseInTx(ctx context.Context, tx *sql.Tx, tenant, publicName string) {
	if tenant == "" || publicName == "" {
		return
	}
	_ = ledger.ClearTenantRoutePause(ctx, tx, tenant, publicName)
}

func (s *Server) listModelChannels(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Ops() {
		return denied
	}
	if err := s.ensureChannelHAMigrated(r.Context()); err != nil {
		return err
	}
	rows, err := s.DB.QueryContext(r.Context(), `SELECT id,public_name,display_name,provider_type,protocol,upstream_base_url,upstream_model,api_key_enc,
		priority,weight,input_limit,output_limit,price_version,input_price,cached_price,output_price,
		wholesale_input_micro,wholesale_cached_micro,wholesale_output_micro,auto_grant,cooldown_until,last_error,failover_count,
		provider_id,channel_group,source_kind,api_key_header,custom_headers_enc,proxy_url,timeout_ms,
		last_probe_at,last_probe_ok,last_probe_latency_ms,consecutive_failures,drained,
		processor,region,retention,enabled,created_at,updated_at
		FROM dynamic_model_channels WHERE tenant=$1 ORDER BY public_name ASC, priority ASC, created_at DESC`, i.Tenant)
	if err != nil {
		return err
	}
	defer rows.Close()
	nowUnix := time.Now().Unix()
	items := []modelChannelView{}
	for rows.Next() {
		var item modelChannelView
		var keyEnc, headersEnc string
		var enabledInt, autoGrantInt, lastProbeOKInt, drainedInt int
		var lastProbeAt, created, updated int64
		if err := rows.Scan(&item.ID, &item.PublicName, &item.DisplayName, &item.ProviderType, &item.Protocol,
			&item.UpstreamBaseURL, &item.UpstreamModel, &keyEnc, &item.Priority, &item.Weight,
			&item.InputLimit, &item.OutputLimit, &item.PriceVersion, &item.InputPrice, &item.CachedPrice, &item.OutputPrice,
			&item.WholesaleInputMicro, &item.WholesaleCachedMicro, &item.WholesaleOutputMicro,
			&autoGrantInt, &item.CooldownUntil, &item.LastError, &item.FailoverCount,
			&item.ProviderID, &item.ChannelGroup, &item.SourceKind, &item.APIKeyHeader, &headersEnc, &item.ProxyURL, &item.TimeoutMS,
			&lastProbeAt, &lastProbeOKInt, &item.LastProbeLatencyMS, &item.ConsecutiveFailures, &drainedInt,
			&item.Processor, &item.Region, &item.Retention, &enabledInt, &created, &updated); err != nil {
			return err
		}
		item.HasCustomHeaders = headersEnc != ""
		item.LastProbeOK = lastProbeOKInt != 0
		item.Drained = drainedInt != 0
		if lastProbeAt > 0 {
			item.LastProbeAt = at(lastProbeAt)
		}
		items = append(items, buildChannelView(s, item, keyEnc, enabledInt, autoGrantInt, created, updated, nowUnix))
	}
	if err := rows.Err(); err != nil {
		return err
	}
	respond(w, 200, map[string]any{"items": items})
	return nil
}

func (s *Server) createModelChannel(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	if err := s.ensureChannelHAMigrated(r.Context()); err != nil {
		return err
	}
	var in modelChannelInput
	if err := decode(w, r, &in); err != nil {
		return err
	}
	whIn, whCa, whOut, err := normalizeChannelInput(s, &in, true)
	if err != nil {
		return err
	}
	if _, staticExists := s.modelRoute(in.PublicName); staticExists {
		return fault{409, "MODEL_NAME_CONFLICT", "模型标识与平台已配置模型重复，请更换名称"}
	}
	keyEnc, err := s.encryptChannelKey(strings.TrimSpace(in.APIKey))
	if err != nil {
		return err
	}
	headersEnc, err := s.encryptCustomHeaders(in.CustomHeaders)
	if err != nil {
		return err
	}
	prio := int64(1)
	if in.Priority != nil {
		prio = *in.Priority
	}
	weight := int64(100)
	if in.Weight != nil {
		weight = *in.Weight
	}
	timeoutMS := defaultChannelTimeoutMS
	if in.TimeoutMS != nil {
		timeoutMS = *in.TimeoutMS
	}
	enabled := 1
	if in.Enabled != nil && !*in.Enabled {
		enabled = 0
	}
	autoGrant := 1
	if in.AutoGrant != nil && !*in.AutoGrant {
		autoGrant = 0
	}
	drained := 0
	if in.Drained != nil && *in.Drained {
		drained = 1
	}
	digestInput := in
	digestInput.APIKey = ""
	digestInput.CustomHeaders = nil
	return s.mutateStatus(w, r, i, digestInput, 201, func(tx *sql.Tx) (any, error) {
		var count int
		if err := tx.QueryRow("SELECT COUNT(*) FROM dynamic_model_channels WHERE tenant=$1", i.Tenant).Scan(&count); err != nil {
			return nil, err
		}
		if count >= maxModelRoutes*4 {
			return nil, fault{409, "CHANNEL_LIMIT_REACHED", "企业自定义模型渠道数量已达上限"}
		}
		id := uuid.NewString()
		now := time.Now().Unix()
		if _, err := tx.Exec(`INSERT INTO dynamic_model_channels
			(id,tenant,public_name,display_name,provider_type,protocol,upstream_base_url,upstream_model,api_key_enc,
			priority,weight,input_limit,output_limit,price_version,input_price,cached_price,output_price,
			wholesale_input_micro,wholesale_cached_micro,wholesale_output_micro,auto_grant,
			provider_id,channel_group,source_kind,api_key_header,custom_headers_enc,proxy_url,timeout_ms,drained,
			processor,region,retention,enabled,created_at,updated_at)
			VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27,$28,$29,$30,$31,$32,$33,$34,$34)`,
			id, i.Tenant, in.PublicName, in.DisplayName, in.ProviderType, in.Protocol, in.UpstreamBaseURL, in.UpstreamModel, keyEnc,
			prio, weight, in.InputLimit, in.OutputLimit, in.PriceVersion, in.InputPrice, in.CachedPrice, in.OutputPrice,
			whIn, whCa, whOut, autoGrant,
			in.ProviderID, in.ChannelGroup, in.SourceKind, in.APIKeyHeader, headersEnc, in.ProxyURL, timeoutMS, drained,
			in.Processor, in.Region, in.Retention, enabled, now); err != nil {
			return nil, err
		}
		clearDynamicRoutePauseInTx(r.Context(), tx, i.Tenant, in.PublicName)
		if enabled == 1 {
			if err := grantDynamicModelWithAutoGrant(r.Context(), tx, i.Tenant, makeModelID(in.PublicName), autoGrant != 0); err != nil {
				return nil, err
			}
		}
		if err := auditMutation(tx, w, i, "model_channel.create", "model_channel", id, in.PublicName,
			auditField("upstream", "", in.UpstreamBaseURL), auditField("protocol", "", in.Protocol)); err != nil {
			return nil, err
		}
		view := modelChannelView{
			ID: id, PublicName: in.PublicName, DisplayName: in.DisplayName,
			ProviderType: in.ProviderType, Protocol: in.Protocol, UpstreamBaseURL: in.UpstreamBaseURL, UpstreamModel: in.UpstreamModel,
			Priority: prio, Weight: weight, InputLimit: in.InputLimit, OutputLimit: in.OutputLimit,
			PriceVersion: in.PriceVersion, InputPrice: in.InputPrice, CachedPrice: in.CachedPrice, OutputPrice: in.OutputPrice,
			WholesaleInputMicro: whIn, WholesaleCachedMicro: whCa, WholesaleOutputMicro: whOut,
			ProviderID: in.ProviderID, ChannelGroup: in.ChannelGroup, SourceKind: in.SourceKind,
			APIKeyHeader: in.APIKeyHeader, HasCustomHeaders: headersEnc != "", ProxyURL: in.ProxyURL, TimeoutMS: timeoutMS,
			Drained:   drained != 0,
			Processor: in.Processor, Region: in.Region, Retention: in.Retention,
		}
		return buildChannelView(s, view, keyEnc, enabled, autoGrant, now, now, now), nil
	})
}

func syncAutoGrant(explicit *bool, source string) int {
	if (explicit == nil && source == "proxy") || (explicit != nil && !*explicit) {
		return 0
	}
	return 1
}

func grantDynamicModelWithAutoGrant(ctx context.Context, tx *sql.Tx, tenant, modelID string, autoGrant bool) error {
	rows, err := tx.QueryContext(ctx, "SELECT subject, model_ids FROM model_grant_sets WHERE tenant=$1 AND model_ids IS NOT NULL", tenant)
	if err != nil {
		return err
	}
	type grantEntry struct {
		subject  string
		modelIDs string
	}
	var entries []grantEntry
	for rows.Next() {
		var e grantEntry
		if err := rows.Scan(&e.subject, &e.modelIDs); err != nil {
			rows.Close()
			return err
		}
		entries = append(entries, e)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, entry := range entries {
		if !autoGrant && entry.subject != platformModelSubject {
			continue
		}
		var ids []string
		if json.Unmarshal([]byte(entry.modelIDs), &ids) != nil {
			continue
		}
		if !slices.Contains(ids, modelID) {
			ids = append(ids, modelID)
			slices.Sort(ids)
			if _, err := tx.ExecContext(ctx, "UPDATE model_grant_sets SET model_ids=$1, version=version+1 WHERE tenant=$2 AND subject=$3",
				j(ids), tenant, entry.subject); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Server) updateModelChannel(w http.ResponseWriter, r *http.Request, i Identity) error {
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
	var in modelChannelInput
	if err := decodeOperationalPatch(w, r, i, &in, "display_name", "channel_group", "enabled", "timeout_ms", "drained", "priority", "weight"); err != nil {
		return err
	}
	in.ClearProxy = in.ClearProxy || r.URL.Query().Get("clear_proxy") == "1"
	digestInput := in
	digestInput.APIKey = ""
	digestInput.CustomHeaders = nil
	return s.mutate(w, r, i, digestInput, func(tx *sql.Tx) (any, error) {
		var cur modelChannelView
		var oldKeyEnc, oldHeadersEnc string
		var oldEnabled, oldAutoGrant, oldDrained, lastProbeOKInt int
		var lastProbeAt, created int64
		err := tx.QueryRow(`SELECT public_name,display_name,provider_type,protocol,upstream_base_url,upstream_model,api_key_enc,
			priority,weight,input_limit,output_limit,price_version,input_price,cached_price,output_price,
			wholesale_input_micro,wholesale_cached_micro,wholesale_output_micro,auto_grant,failover_count,
			provider_id,channel_group,source_kind,api_key_header,custom_headers_enc,proxy_url,timeout_ms,
			last_probe_at,last_probe_ok,last_probe_latency_ms,drained,
			processor,region,retention,enabled,created_at
			FROM dynamic_model_channels WHERE id=$1 AND tenant=$2`, id, i.Tenant).
			Scan(&cur.PublicName, &cur.DisplayName, &cur.ProviderType, &cur.Protocol, &cur.UpstreamBaseURL, &cur.UpstreamModel, &oldKeyEnc,
				&cur.Priority, &cur.Weight, &cur.InputLimit, &cur.OutputLimit, &cur.PriceVersion, &cur.InputPrice, &cur.CachedPrice, &cur.OutputPrice,
				&cur.WholesaleInputMicro, &cur.WholesaleCachedMicro, &cur.WholesaleOutputMicro, &oldAutoGrant, &cur.FailoverCount,
				&cur.ProviderID, &cur.ChannelGroup, &cur.SourceKind, &cur.APIKeyHeader, &oldHeadersEnc, &cur.ProxyURL, &cur.TimeoutMS,
				&lastProbeAt, &lastProbeOKInt, &cur.LastProbeLatencyMS, &oldDrained,
				&cur.Processor, &cur.Region, &cur.Retention, &oldEnabled, &created)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, notFound
		}
		if err != nil {
			return nil, err
		}

		merged := in
		if !i.Admin() {
			merged.Processor, merged.Region, merged.Retention = cur.Processor, cur.Region, cur.Retention
		}
		if strings.TrimSpace(merged.PublicName) == "" {
			merged.PublicName = cur.PublicName
		}
		if strings.TrimSpace(merged.DisplayName) == "" {
			merged.DisplayName = cur.DisplayName
		}
		if strings.TrimSpace(merged.ProviderType) == "" && strings.TrimSpace(merged.Provider) == "" {
			merged.ProviderType = cur.ProviderType
		}
		if strings.TrimSpace(merged.Protocol) == "" {
			merged.Protocol = cur.Protocol
		}
		if strings.TrimSpace(merged.UpstreamBaseURL) == "" && strings.TrimSpace(merged.UpstreamURL) == "" {
			merged.UpstreamBaseURL = cur.UpstreamBaseURL
		}
		if strings.TrimSpace(merged.UpstreamModel) == "" {
			merged.UpstreamModel = cur.UpstreamModel
		}
		if strings.TrimSpace(merged.ProviderID) == "" {
			merged.ProviderID = cur.ProviderID
		}
		if strings.TrimSpace(merged.ChannelGroup) == "" {
			merged.ChannelGroup = cur.ChannelGroup
		}
		if strings.TrimSpace(merged.SourceKind) == "" {
			merged.SourceKind = cur.SourceKind
		}
		if strings.TrimSpace(merged.APIKeyHeader) == "" {
			merged.APIKeyHeader = cur.APIKeyHeader
		}
		var keepLegacyProxy bool
		merged.ProxyURL, keepLegacyProxy = mergeProxyInput(merged.ProxyURL, cur.ProxyURL, merged.ClearProxy)
		if merged.TimeoutMS == nil && cur.TimeoutMS > 0 {
			tm := cur.TimeoutMS
			merged.TimeoutMS = &tm
		}
		if merged.InputLimit == 0 {
			merged.InputLimit = cur.InputLimit
		}
		if merged.OutputLimit == 0 {
			merged.OutputLimit = cur.OutputLimit
		}
		if strings.TrimSpace(merged.PriceVersion) == "" {
			merged.PriceVersion = cur.PriceVersion
		}
		if merged.RetailDiscount == nil {
			if strings.TrimSpace(merged.InputPrice) == "" && strings.TrimSpace(merged.InputPrice1M) == "" && merged.InputPriceMicro == nil {
				merged.InputPrice = cur.InputPrice
			}
			if strings.TrimSpace(merged.CachedPrice) == "" && strings.TrimSpace(merged.CachedPrice1M) == "" && merged.CachedMicro == nil {
				merged.CachedPrice = cur.CachedPrice
			}
			if strings.TrimSpace(merged.OutputPrice) == "" && strings.TrimSpace(merged.OutputPrice1M) == "" && merged.OutputMicro == nil {
				merged.OutputPrice = cur.OutputPrice
			}
		}
		hasWhIn := strings.TrimSpace(merged.WholesaleIn1M) != "" || strings.TrimSpace(merged.WholesaleInM) != "" || merged.WholesaleInMic != nil || merged.WholDiscount != nil
		hasWhCa := strings.TrimSpace(merged.WholesaleCa1M) != "" || strings.TrimSpace(merged.WholesaleCaM) != "" || merged.WholesaleCaMic != nil || merged.WholDiscount != nil
		hasWhOut := strings.TrimSpace(merged.WholesaleOut1M) != "" || strings.TrimSpace(merged.WholesaleOutM) != "" || merged.WholesaleOutMic != nil || merged.WholDiscount != nil

		whIn, whCa, whOut, err := normalizeChannelInput(s, &merged, false)
		if err != nil {
			return nil, err
		}
		if keepLegacyProxy {
			merged.ProxyURL = cur.ProxyURL
		} else if merged.ClearProxy {
			merged.ProxyURL = ""
		}
		if !sameChannelDestination(merged.UpstreamBaseURL, merged.ProxyURL, cur.UpstreamBaseURL, cur.ProxyURL) {
			if err := requireSecretRotation(oldKeyEnc != "" && strings.TrimSpace(merged.APIKey) == "" && !merged.ClearAPIKey,
				oldHeadersEnc != "" && len(merged.CustomHeaders) == 0 && !merged.ClearCustomHeaders); err != nil {
				return nil, err
			}
		}
		if !hasWhIn {
			whIn = cur.WholesaleInputMicro
		}
		if !hasWhCa {
			whCa = cur.WholesaleCachedMicro
		}
		if !hasWhOut {
			whOut = cur.WholesaleOutputMicro
		}

		if merged.PublicName != cur.PublicName {
			if _, staticExists := s.modelRoute(merged.PublicName); staticExists {
				return nil, fault{409, "MODEL_NAME_CONFLICT", "模型标识与平台已配置模型重复"}
			}
		}
		keyEnc := oldKeyEnc
		if merged.ClearAPIKey {
			keyEnc = ""
		} else if strings.TrimSpace(merged.APIKey) != "" {
			keyEnc, err = s.encryptChannelKey(strings.TrimSpace(merged.APIKey))
			if err != nil {
				return nil, err
			}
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
		prio := cur.Priority
		if prio < 1 {
			prio = 1
		}
		if merged.Priority != nil {
			prio = *merged.Priority
		}
		weight := cur.Weight
		if weight < 1 {
			weight = 100
		}
		if merged.Weight != nil {
			weight = *merged.Weight
		}
		timeoutMS := cur.TimeoutMS
		if timeoutMS <= 0 {
			timeoutMS = defaultChannelTimeoutMS
		}
		if merged.TimeoutMS != nil {
			timeoutMS = *merged.TimeoutMS
		}
		enabled := oldEnabled
		if merged.Enabled != nil {
			if *merged.Enabled {
				enabled = 1
			} else {
				enabled = 0
			}
		}
		autoGrant := oldAutoGrant
		if merged.AutoGrant != nil {
			if *merged.AutoGrant {
				autoGrant = 1
			} else {
				autoGrant = 0
			}
		}
		drained := oldDrained
		if merged.Drained != nil {
			if *merged.Drained {
				drained = 1
			} else {
				drained = 0
			}
		}
		now := time.Now().Unix()
		if !i.Admin() {
			if _, err := tx.ExecContext(r.Context(), `UPDATE dynamic_model_channels SET display_name=$1,channel_group=$2,priority=$3,weight=$4,timeout_ms=$5,drained=$6,enabled=$7,updated_at=$8
				WHERE id=$9 AND tenant=$10`, merged.DisplayName, merged.ChannelGroup, prio, weight, timeoutMS, drained, enabled, now, id, i.Tenant); err != nil {
				return nil, err
			}
		} else if _, err := tx.Exec(`UPDATE dynamic_model_channels SET
			public_name=$1,display_name=$2,provider_type=$3,protocol=$4,upstream_base_url=$5,upstream_model=$6,api_key_enc=$7,
			priority=$8,weight=$9,input_limit=$10,output_limit=$11,price_version=$12,input_price=$13,cached_price=$14,output_price=$15,
			wholesale_input_micro=$16,wholesale_cached_micro=$17,wholesale_output_micro=$18,auto_grant=$19,
			cooldown_until=0,consecutive_failures=0,last_error='',
			provider_id=$20,channel_group=$21,source_kind=$22,api_key_header=$23,custom_headers_enc=$24,proxy_url=$25,timeout_ms=$26,drained=$27,
			processor=$28,region=$29,retention=$30,enabled=$31,updated_at=$32
			WHERE id=$33 AND tenant=$34`,
			merged.PublicName, merged.DisplayName, merged.ProviderType, merged.Protocol, merged.UpstreamBaseURL, merged.UpstreamModel, keyEnc,
			prio, weight, merged.InputLimit, merged.OutputLimit, merged.PriceVersion, merged.InputPrice, merged.CachedPrice, merged.OutputPrice,
			whIn, whCa, whOut, autoGrant,
			merged.ProviderID, merged.ChannelGroup, merged.SourceKind, merged.APIKeyHeader, headersEnc, merged.ProxyURL, timeoutMS, drained,
			merged.Processor, merged.Region, merged.Retention, enabled, now, id, i.Tenant); err != nil {
			return nil, err
		}
		clearDynamicRoutePauseInTx(r.Context(), tx, i.Tenant, cur.PublicName)
		clearDynamicRoutePauseInTx(r.Context(), tx, i.Tenant, merged.PublicName)
		if i.Admin() && enabled == 1 && autoGrant != 0 {
			if err := grantDynamicModelWithAutoGrant(r.Context(), tx, i.Tenant, makeModelID(merged.PublicName), true); err != nil {
				return nil, err
			}
		}
		if err := auditMutation(tx, w, i, "model_channel.update", "model_channel", id, merged.PublicName,
			auditField("public_name", cur.PublicName, merged.PublicName), auditBool("enabled", oldEnabled != 0, enabled != 0)); err != nil {
			return nil, err
		}
		view := modelChannelView{
			ID: id, PublicName: merged.PublicName, DisplayName: merged.DisplayName,
			ProviderType: merged.ProviderType, Protocol: merged.Protocol, UpstreamBaseURL: merged.UpstreamBaseURL, UpstreamModel: merged.UpstreamModel,
			Priority: prio, Weight: weight, InputLimit: merged.InputLimit, OutputLimit: merged.OutputLimit,
			PriceVersion: merged.PriceVersion, InputPrice: merged.InputPrice, CachedPrice: merged.CachedPrice, OutputPrice: merged.OutputPrice,
			WholesaleInputMicro: whIn, WholesaleCachedMicro: whCa, WholesaleOutputMicro: whOut,
			ProviderID: merged.ProviderID, ChannelGroup: merged.ChannelGroup, SourceKind: merged.SourceKind,
			APIKeyHeader: merged.APIKeyHeader, HasCustomHeaders: headersEnc != "", ProxyURL: merged.ProxyURL, TimeoutMS: timeoutMS,
			LastProbeOK: lastProbeOKInt != 0, LastProbeLatencyMS: cur.LastProbeLatencyMS, Drained: drained != 0,
			FailoverCount: cur.FailoverCount, Processor: merged.Processor, Region: merged.Region, Retention: merged.Retention,
		}
		if lastProbeAt > 0 {
			view.LastProbeAt = at(lastProbeAt)
		}
		return buildChannelView(s, view, keyEnc, enabled, autoGrant, created, now, now), nil
	})
}

func (s *Server) deleteModelChannel(w http.ResponseWriter, r *http.Request, i Identity) error {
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
	return s.mutate(w, r, i, map[string]string{"id": id}, func(tx *sql.Tx) (any, error) {
		var name string
		err := tx.QueryRow("SELECT public_name FROM dynamic_model_channels WHERE id=$1 AND tenant=$2", id, i.Tenant).Scan(&name)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, notFound
		}
		if err != nil {
			return nil, err
		}
		if _, err := tx.Exec("DELETE FROM dynamic_model_channels WHERE id=$1 AND tenant=$2", id, i.Tenant); err != nil {
			return nil, err
		}
		clearDynamicRoutePauseInTx(r.Context(), tx, i.Tenant, name)
		if err := auditMutation(tx, w, i, "model_channel.delete", "model_channel", id, name, auditField("public_name", name, "")); err != nil {
			return nil, err
		}
		return map[string]any{"deleted": true, "id": id}, nil
	})
}

func (s *Server) executeChannelProbe(ctx context.Context, base, proto, provider, upModel, key string) (ok bool, status int, latency int64, detectedProto, modelEcho, msg string) {
	return s.executeChannelProbeWithOptions(ctx, base, proto, provider, upModel, key, "", nil, "", defaultChannelTimeoutMS)
}

func (s *Server) executeChannelProbeWithOptions(ctx context.Context, base, proto, provider, upModel, key, apiKeyHeader string, customHeaders map[string]string, proxyURL string, timeoutMS int64) (ok bool, status int, latency int64, detectedProto, modelEcho, msg string) {
	if upModel == "" {
		upModel = "gpt-4o-mini"
	}
	client := s.httpClientForChannel(&channelCandidate{ProxyURL: proxyURL, TimeoutMS: timeoutMS})
	secrets := collectChannelSecrets(key, customHeaders, proxyURL)
	tryOnce := func(tryProto string) (bool, int, int64, string, string) {
		chatURL, respURL, anthURL := deriveChannelAllEndpoints(base, tryProto, provider)
		var targetURL string
		var payload []byte
		isAnthropic := false
		switch {
		case anthURL != "":
			isAnthropic = true
			targetURL = anthURL
			payload, _ = json.Marshal(map[string]any{
				"model":      upModel,
				"max_tokens": 8,
				"messages":   []map[string]string{{"role": "user", "content": "ping"}},
			})
		case chatURL != "":
			targetURL = chatURL
			payload, _ = json.Marshal(map[string]any{
				"model":      upModel,
				"messages":   []map[string]string{{"role": "user", "content": "ping"}},
				"max_tokens": 8,
				"stream":     false,
			})
		default:
			targetURL = respURL
			payload, _ = json.Marshal(map[string]any{
				"model":             upModel,
				"input":             "ping",
				"max_output_tokens": 16,
				"stream":            false,
			})
		}
		pCtx, cancel := context.WithTimeout(ctx, 18*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(pCtx, http.MethodPost, targetURL, bytes.NewReader(payload))
		if err != nil {
			return false, 0, 0, "", "请求地址无效"
		}
		req.Header.Set("Content-Type", "application/json")
		applyChannelAuthAndHeaders(req, key, apiKeyHeader, customHeaders, isAnthropic)
		if isAnthropic {
			req.Header.Set("anthropic-version", "2023-06-01")
		}
		started := time.Now()
		resp, err := client.Do(req)
		elapsed := time.Since(started).Milliseconds()
		if err != nil {
			return false, 0, elapsed, "", "无法连接上游服务：" + sanitizeUpstreamDiagnosticWithSecrets(err.Error(), secrets...)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))
		if resp.StatusCode == 400 && chatURL != "" && strings.Contains(string(body), "max_completion_tokens") {
			altPayload, _ := json.Marshal(map[string]any{
				"model":                 upModel,
				"messages":              []map[string]string{{"role": "user", "content": "ping"}},
				"max_completion_tokens": 16,
				"stream":                false,
			})
			req2, _ := http.NewRequestWithContext(pCtx, http.MethodPost, targetURL, bytes.NewReader(altPayload))
			req2.Header.Set("Content-Type", "application/json")
			applyChannelAuthAndHeaders(req2, key, apiKeyHeader, customHeaders, false)
			if resp2, err2 := client.Do(req2); err2 == nil {
				body, _ = io.ReadAll(io.LimitReader(resp2.Body, 8<<10))
				resp2.Body.Close()
				resp.StatusCode = resp2.StatusCode
			}
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return false, resp.StatusCode, elapsed, "", sanitizeUpstreamDiagnosticWithSecrets(string(body), secrets...)
		}
		var echo struct {
			Model string `json:"model"`
		}
		_ = json.Unmarshal(body, &echo)
		return true, resp.StatusCode, elapsed, scrubUpstreamSecrets(echo.Model, secrets...), fmt.Sprintf("连接正常 (HTTP %d)", resp.StatusCode)
	}

	normProto := strings.ToLower(strings.TrimSpace(proto))
	if normProto == "" {
		if provider == "anthropic" || provider == "claude" {
			normProto = "anthropic"
		} else {
			normProto = "chat_completions"
		}
	}
	if normProto == "auto" {
		for _, candidateProto := range []string{"chat_completions", "responses", "anthropic"} {
			ok, status, latency, modelEcho, msg = tryOnce(candidateProto)
			if ok {
				return true, status, latency, candidateProto, modelEcho, msg
			}
		}
		return false, status, latency, "chat_completions", "", msg
	}
	ok, status, latency, modelEcho, msg = tryOnce(normProto)
	detectedProto = normProto
	if detectedProto == "both" {
		detectedProto = "chat_completions"
	}
	return ok, status, latency, detectedProto, modelEcho, msg
}

func (s *Server) testModelChannel(w http.ResponseWriter, r *http.Request, i Identity) error {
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
	var pubName, provType, proto, base, upModel, keyEnc, keyHeader, headersEnc, proxyURL string
	var timeoutMS int64
	err := s.DB.QueryRowContext(r.Context(), `SELECT public_name,provider_type,protocol,upstream_base_url,upstream_model,api_key_enc,api_key_header,custom_headers_enc,proxy_url,timeout_ms
		FROM dynamic_model_channels WHERE id=$1 AND tenant=$2`, id, i.Tenant).Scan(&pubName, &provType, &proto, &base, &upModel, &keyEnc, &keyHeader, &headersEnc, &proxyURL, &timeoutMS)
	if errors.Is(err, sql.ErrNoRows) {
		return notFound
	}
	if err != nil {
		return err
	}
	if proxyURL, err = validateProxyURL(proxyURL, s.Config.SelfHosted || s.Config.AllowLANHTTP); err != nil {
		return err
	}
	if _, vErr := s.validChannelURL(base); vErr != nil {
		respond(w, 200, map[string]any{
			"ok":                false,
			"http_status":       0,
			"latency_ms":        0,
			"detected_protocol": proto,
			"model_echo":        "",
			"message":           "模型服务地址被安全策略拦截（禁止访问云元数据或未授权内网地址）",
			"detail":            "模型服务地址被安全策略拦截（禁止访问云元数据或未授权内网地址）",
		})
		return nil
	}
	key, err := s.decryptChannelKey(keyEnc)
	if err != nil {
		return err
	}
	customHeaders := s.decryptCustomHeaders(headersEnc)
	ok, statusCode, latency, detected, echo, detail := s.executeChannelProbeWithOptions(r.Context(), base, proto, provType, upModel, key, keyHeader, customHeaders, proxyURL, timeoutMS)
	now := time.Now().Unix()
	if ok {
		_, _ = s.DB.ExecContext(r.Context(), `UPDATE dynamic_model_channels
			SET cooldown_until=0, consecutive_failures=0, last_error='', last_probe_at=$1, last_probe_ok=1, last_probe_latency_ms=$2, updated_at=$1
			WHERE id=$3 AND tenant=$4`, now, latency, id, i.Tenant)
		s.recordChannelEvent(r.Context(), i.Tenant, id, pubName, "probe_ok", statusCode, "", detail, "", latency)
	} else {
		_, _ = s.DB.ExecContext(r.Context(), `UPDATE dynamic_model_channels
			SET last_probe_at=$1, last_probe_ok=0, last_probe_latency_ms=$2, last_error=$3, updated_at=$1
			WHERE id=$4 AND tenant=$5`, now, latency, sanitizeUpstreamDiagnosticWithSecrets(detail, collectChannelSecrets(key, customHeaders, proxyURL)...), id, i.Tenant)
		s.recordChannelEvent(r.Context(), i.Tenant, id, pubName, "probe_failed", statusCode, classifyGatewayErrorCode(nil, statusCode), detail, "", latency)
	}
	respond(w, 200, map[string]any{
		"ok":                ok,
		"http_status":       statusCode,
		"latency_ms":        latency,
		"detected_protocol": detected,
		"model_echo":        echo,
		"message":           detail,
		"detail":            detail,
	})
	return nil
}

// probeModelChannel implements POST /api/v1/tenant/model-channels/probe for pre-save connectivity validation.
func (s *Server) probeModelChannel(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Ops() {
		return denied
	}
	if err := s.ensureChannelHAMigrated(r.Context()); err != nil {
		return err
	}
	var req struct {
		ChannelID       string            `json:"channel_id"`
		Provider        string            `json:"provider"`
		ProviderType    string            `json:"provider_type"`
		Protocol        string            `json:"protocol"`
		UpstreamURL     string            `json:"upstream_url"`
		UpstreamBaseURL string            `json:"upstream_base_url"`
		UpstreamModel   string            `json:"upstream_model"`
		PublicName      string            `json:"public_name"`
		APIKey          string            `json:"api_key"`
		APIKeyHeader    string            `json:"api_key_header"`
		CustomHeaders   map[string]string `json:"custom_headers"`
		ProxyURL        string            `json:"proxy_url"`
		TimeoutMS       int64             `json:"timeout_ms"`
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil || json.Unmarshal(raw, &req) != nil {
		return invalid
	}
	base := strings.TrimSpace(req.UpstreamURL)
	if base == "" {
		base = strings.TrimSpace(req.UpstreamBaseURL)
	}
	base, err = s.validChannelURL(base)
	if err != nil {
		return err
	}
	if req.ProxyURL, err = validateProxyURL(req.ProxyURL, s.Config.SelfHosted || s.Config.AllowLANHTTP); err != nil {
		return err
	}
	if err := validateCustomHeadersMap(req.CustomHeaders); err != nil {
		return err
	}
	provider := strings.ToLower(strings.TrimSpace(req.Provider))
	if provider == "" {
		provider = strings.ToLower(strings.TrimSpace(req.ProviderType))
	}
	upModel := strings.TrimSpace(req.UpstreamModel)
	if upModel == "" {
		upModel = strings.TrimSpace(req.PublicName)
	}
	key, err := s.resolveChannelCredentials(r.Context(), i.Tenant, req.ChannelID, base, req.ProxyURL, req.APIKey, &req.APIKeyHeader, &req.CustomHeaders, true)
	if err != nil {
		return err
	}
	ok, statusCode, latency, detected, echo, msg := s.executeChannelProbeWithOptions(r.Context(), base, req.Protocol, provider, upModel, key, req.APIKeyHeader, req.CustomHeaders, req.ProxyURL, req.TimeoutMS)
	respond(w, 200, map[string]any{
		"ok":                ok,
		"http_status":       statusCode,
		"latency_ms":        latency,
		"detected_protocol": detected,
		"model_echo":        echo,
		"message":           msg,
		"detail":            msg,
	})
	return nil
}

type discoveredModelItem struct {
	UpstreamModel       string  `json:"upstream_model"`
	PublicName          string  `json:"public_name"`
	DisplayName         string  `json:"display_name"`
	Protocol            string  `json:"protocol"`
	OfficialInputCNY1M  float64 `json:"official_input_cny_1m"`
	OfficialCachedCNY1M float64 `json:"official_cached_cny_1m"`
	OfficialOutputCNY1M float64 `json:"official_output_cny_1m"`
	InputLimit          int64   `json:"input_limit"`
	OutputLimit         int64   `json:"output_limit"`
	MatchedCatalog      bool    `json:"matched_catalog"`
}

func (s *Server) fetchDiscoveredModels(parentCtx context.Context, base, provider, key, apiKeyHeader string, customHeaders map[string]string, proxyURL string, timeoutMS int64) ([]discoveredModelItem, error) {
	secrets := collectChannelSecrets(key, customHeaders, proxyURL)
	rootBase := strings.TrimRight(base, "/")
	for _, suffix := range []string{"/chat/completions", "/responses", "/messages"} {
		rootBase = replacePathSuffixPreservingQuery(rootBase, suffix, "")
	}
	p := pathWithoutQuery(rootBase)
	var candidateURLs []string
	if strings.HasSuffix(p, "/models") || strings.HasSuffix(p, "/api/tags") {
		candidateURLs = []string{rootBase}
	} else {
		candidateURLs = append(candidateURLs, replacePathSuffixPreservingQuery(rootBase, "", "/models"))
		if !strings.HasSuffix(p, "/v1") {
			candidateURLs = append(candidateURLs, replacePathSuffixPreservingQuery(rootBase, "", "/v1/models"))
		}
		// Ollama native discovery fallback (/api/tags)
		if u, err := url.Parse(rootBase); err == nil && u.Host != "" {
			u.Path = "/api/tags"
			u.RawQuery = ""
			candidateURLs = append(candidateURLs, u.String())
		}
	}

	client := s.httpClientForChannel(&channelCandidate{ProxyURL: proxyURL, TimeoutMS: timeoutMS})
	var body []byte
	var lastStatus int
	var lastErr error
	ctx, cancel := context.WithTimeout(parentCtx, 15*time.Second)
	defer cancel()
	for _, target := range candidateURLs {
		uReq, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if reqErr != nil {
			lastErr = reqErr
			continue
		}
		uReq.Header.Set("Accept", "application/json")
		applyChannelAuthAndHeaders(uReq, key, apiKeyHeader, customHeaders, true)
		uReq.Header.Set("anthropic-version", "2023-06-01")
		resp, doErr := client.Do(uReq)
		if doErr != nil {
			lastErr = doErr
			continue
		}
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
		resp.Body.Close()
		lastStatus = resp.StatusCode
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			body = b
			break
		}
	}
	if body == nil {
		detail := "上游 /models 接口返回异常"
		if lastErr != nil {
			detail = "无法连接上游 /models 接口：" + sanitizeUpstreamDiagnosticWithSecrets(lastErr.Error(), secrets...)
		} else if lastStatus > 0 {
			detail = fmt.Sprintf("上游 /models 返回 HTTP %d", lastStatus)
		}
		return nil, fault{502, "UPSTREAM_DISCOVER_FAILED", detail}
	}

	var parsed struct {
		Data []struct {
			ID          string `json:"id"`
			DisplayName string `json:"display_name"`
		} `json:"data"`
		Models []struct {
			ID    string `json:"id"`
			Name  string `json:"name"`
			Model string `json:"model"`
		} `json:"models"`
	}
	if json.Unmarshal(body, &parsed) != nil {
		return nil, fault{502, "UPSTREAM_DISCOVER_INVALID", "上游返回的模型列表不是有效 JSON"}
	}

	defaultProto := "chat_completions"
	switch provider {
	case "anthropic", "claude":
		defaultProto = "anthropic"
	case "sub2api":
		defaultProto = "both"
	}

	type rawEntry struct {
		id, name string
	}
	var rawModels []rawEntry
	for _, d := range parsed.Data {
		if strings.TrimSpace(d.ID) != "" {
			rawModels = append(rawModels, rawEntry{id: strings.TrimSpace(d.ID), name: strings.TrimSpace(d.DisplayName)})
		}
	}
	for _, m := range parsed.Models {
		id := strings.TrimSpace(m.ID)
		if id == "" {
			id = strings.TrimSpace(m.Model)
		}
		if id == "" {
			id = strings.TrimSpace(m.Name)
		}
		if id != "" {
			rawModels = append(rawModels, rawEntry{id: id, name: strings.TrimSpace(m.Name)})
		}
	}

	seen := map[string]bool{}
	models := make([]discoveredModelItem, 0, len(rawModels))
	for _, rm := range rawModels {
		if !modelNamePattern.MatchString(rm.id) || seen[rm.id] || slices.Contains(secrets, rm.id) {
			continue
		}
		seen[rm.id] = true
		pubName := rm.id
		if idx := strings.LastIndex(pubName, "/"); idx >= 0 && idx+1 < len(pubName) && modelNamePattern.MatchString(pubName[idx+1:]) {
			pubName = pubName[idx+1:]
		}
		if preset, ok := matchCatalogModel(rm.id); ok {
			proto := preset.Protocol
			if provider != "" && provider != "anthropic" && provider != "claude" && proto == "anthropic" {
				proto = "chat_completions"
			}
			models = append(models, discoveredModelItem{
				UpstreamModel:       rm.id,
				PublicName:          pubName,
				DisplayName:         preset.DisplayName,
				Protocol:            proto,
				OfficialInputCNY1M:  preset.OfficialInputCNY1M,
				OfficialCachedCNY1M: preset.OfficialCachedCNY1M,
				OfficialOutputCNY1M: preset.OfficialOutputCNY1M,
				InputLimit:          preset.InputLimit,
				OutputLimit:         preset.OutputLimit,
				MatchedCatalog:      true,
			})
		} else {
			disp := rm.name
			if disp != "" {
				disp = scrubUpstreamSecrets(disp, secrets...)
			}
			if disp == "" || !validSkillText(disp, 128) {
				disp = pubName
			}
			models = append(models, discoveredModelItem{
				UpstreamModel:       rm.id,
				PublicName:          pubName,
				DisplayName:         disp,
				Protocol:            defaultProto,
				OfficialInputCNY1M:  0,
				OfficialCachedCNY1M: 0,
				OfficialOutputCNY1M: 0,
				InputLimit:          128000,
				OutputLimit:         8192,
				MatchedCatalog:      false,
			})
		}
	}
	return models, nil
}

// discoverModelChannel implements POST /api/v1/tenant/model-channels/discover,
// fetching GET <upstream>/models (or Ollama /api/tags) and matching models against BuiltinModelCatalog.
func (s *Server) discoverModelChannel(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Ops() {
		return denied
	}
	if err := s.ensureChannelHAMigrated(r.Context()); err != nil {
		return err
	}
	var req struct {
		ChannelID       string            `json:"channel_id"`
		Provider        string            `json:"provider"`
		ProviderType    string            `json:"provider_type"`
		UpstreamURL     string            `json:"upstream_url"`
		UpstreamBaseURL string            `json:"upstream_base_url"`
		APIKey          string            `json:"api_key"`
		APIKeyHeader    string            `json:"api_key_header"`
		CustomHeaders   map[string]string `json:"custom_headers"`
		ProxyURL        string            `json:"proxy_url"`
		TimeoutMS       int64             `json:"timeout_ms"`
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil || json.Unmarshal(raw, &req) != nil {
		return invalid
	}
	base := strings.TrimSpace(req.UpstreamURL)
	if base == "" {
		base = strings.TrimSpace(req.UpstreamBaseURL)
	}
	base, err = s.validChannelURL(base)
	if err != nil {
		return err
	}
	if req.ProxyURL, err = validateProxyURL(req.ProxyURL, s.Config.SelfHosted || s.Config.AllowLANHTTP); err != nil {
		return err
	}
	if err := validateCustomHeadersMap(req.CustomHeaders); err != nil {
		return err
	}
	provider := strings.ToLower(strings.TrimSpace(req.Provider))
	if provider == "" {
		provider = strings.ToLower(strings.TrimSpace(req.ProviderType))
	}
	key, err := s.resolveChannelCredentials(r.Context(), i.Tenant, req.ChannelID, base, req.ProxyURL, req.APIKey, &req.APIKeyHeader, &req.CustomHeaders, true)
	if err != nil {
		return err
	}
	models, err := s.fetchDiscoveredModels(r.Context(), base, provider, key, req.APIKeyHeader, req.CustomHeaders, req.ProxyURL, req.TimeoutMS)
	if err != nil {
		return err
	}
	respond(w, 200, map[string]any{"models": models, "items": models})
	return nil
}

type batchChannelModelItem struct {
	PublicName          string   `json:"public_name"`
	DisplayName         string   `json:"display_name"`
	UpstreamModel       string   `json:"upstream_model"`
	Protocol            string   `json:"protocol"`
	InputPrice          string   `json:"input_cny_per_million"`
	CachedPrice         string   `json:"cached_input_cny_per_million"`
	OutputPrice         string   `json:"output_cny_per_million"`
	InputPrice1M        string   `json:"input_price_cny_per_1m"`
	CachedPrice1M       string   `json:"cached_price_cny_per_1m"`
	OutputPrice1M       string   `json:"output_price_cny_per_1m"`
	InputPriceMicro     *int64   `json:"input_price_micro"`
	CachedPriceMicro    *int64   `json:"cached_price_micro"`
	OutputPriceMicro    *int64   `json:"output_price_micro"`
	WholesaleInput1M    string   `json:"wholesale_input_cny_per_1m"`
	WholesaleCached1M   string   `json:"wholesale_cached_cny_per_1m"`
	WholesaleOutput1M   string   `json:"wholesale_output_cny_per_1m"`
	WholesaleInputMicro *int64   `json:"wholesale_input_micro"`
	WholesaleCacheMicro *int64   `json:"wholesale_cached_micro"`
	WholesaleOutMicro   *int64   `json:"wholesale_output_micro"`
	OfficialInput1M     *float64 `json:"official_input_cny_1m"`
	OfficialCached1M    *float64 `json:"official_cached_cny_1m"`
	OfficialOutput1M    *float64 `json:"official_output_cny_1m"`
	InputLimit          int64    `json:"input_limit"`
	OutputLimit         int64    `json:"output_limit"`
}

// batchCreateModelChannels implements POST /api/v1/tenant/model-channels/batch.
func (s *Server) batchCreateModelChannels(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !i.Admin() {
		return denied
	}
	if err := s.ensureChannelHAMigrated(r.Context()); err != nil {
		return err
	}
	var req struct {
		Provider          string                  `json:"provider"`
		ProviderType      string                  `json:"provider_type"`
		ProviderID        string                  `json:"provider_id"`
		ChannelGroup      string                  `json:"channel_group"`
		SourceKind        string                  `json:"source_kind"`
		UpstreamURL       string                  `json:"upstream_url"`
		UpstreamBaseURL   string                  `json:"upstream_base_url"`
		APIKey            string                  `json:"api_key"`
		APIKeyHeader      string                  `json:"api_key_header"`
		CustomHeaders     map[string]string       `json:"custom_headers"`
		ProxyURL          string                  `json:"proxy_url"`
		TimeoutMS         *int64                  `json:"timeout_ms"`
		ChannelID         string                  `json:"channel_id"`
		Priority          *int64                  `json:"priority"`
		Weight            *int64                  `json:"weight"`
		RetailDiscount    *float64                `json:"retail_discount"`
		WholesaleDiscount *float64                `json:"wholesale_discount"`
		AutoGrant         *bool                   `json:"auto_grant"`
		Models            []batchChannelModelItem `json:"models"`
	}
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 2<<20))
	if err != nil || json.Unmarshal(raw, &req) != nil || len(req.Models) == 0 || len(req.Models) > maxModelRoutes {
		return invalid
	}
	base := strings.TrimSpace(req.UpstreamURL)
	if base == "" {
		base = strings.TrimSpace(req.UpstreamBaseURL)
	}
	provider := strings.ToLower(strings.TrimSpace(req.Provider))
	if provider == "" {
		provider = strings.ToLower(strings.TrimSpace(req.ProviderType))
	}
	key, err := s.resolveChannelCredentials(r.Context(), i.Tenant, req.ChannelID, base, req.ProxyURL, req.APIKey, &req.APIKeyHeader, &req.CustomHeaders, false)
	if err != nil {
		return err
	}
	keyEnc, err := s.encryptChannelKey(key)
	if err != nil {
		return err
	}
	if err := validateCustomHeadersMap(req.CustomHeaders); err != nil {
		return err
	}
	headersEnc, err := s.encryptCustomHeaders(req.CustomHeaders)
	if err != nil {
		return err
	}

	retailDisc := 1.0
	if req.RetailDiscount != nil && *req.RetailDiscount >= 0 {
		retailDisc = *req.RetailDiscount
	}
	wholDisc := 1.0
	if req.WholesaleDiscount != nil && *req.WholesaleDiscount >= 0 {
		wholDisc = *req.WholesaleDiscount
	}

	type preparedRow struct {
		in                modelChannelInput
		whIn, whCa, whOut int64
		prio, weight      int64
	}
	prepared := make([]preparedRow, 0, len(req.Models))
	for _, m := range req.Models {
		inMic := m.InputPriceMicro
		caMic := m.CachedPriceMicro
		outMic := m.OutputPriceMicro
		whInMic := m.WholesaleInputMicro
		whCaMic := m.WholesaleCacheMicro
		whOutMic := m.WholesaleOutMicro

		if inMic == nil && m.InputPrice == "" && m.InputPrice1M == "" && m.OfficialInput1M != nil {
			v := floatCNYToMicro(*m.OfficialInput1M, retailDisc)
			inMic = &v
		}
		if caMic == nil && m.CachedPrice == "" && m.CachedPrice1M == "" && m.OfficialCached1M != nil {
			v := floatCNYToMicro(*m.OfficialCached1M, retailDisc)
			caMic = &v
		}
		if outMic == nil && m.OutputPrice == "" && m.OutputPrice1M == "" && m.OfficialOutput1M != nil {
			v := floatCNYToMicro(*m.OfficialOutput1M, retailDisc)
			outMic = &v
		}
		if whInMic == nil && m.WholesaleInput1M == "" && m.OfficialInput1M != nil && req.WholesaleDiscount != nil {
			v := floatCNYToMicro(*m.OfficialInput1M, wholDisc)
			whInMic = &v
		}
		if whCaMic == nil && m.WholesaleCached1M == "" && m.OfficialCached1M != nil && req.WholesaleDiscount != nil {
			v := floatCNYToMicro(*m.OfficialCached1M, wholDisc)
			whCaMic = &v
		}
		if whOutMic == nil && m.WholesaleOutput1M == "" && m.OfficialOutput1M != nil && req.WholesaleDiscount != nil {
			v := floatCNYToMicro(*m.OfficialOutput1M, wholDisc)
			whOutMic = &v
		}

		pub := strings.TrimSpace(m.PublicName)
		if pub == "" {
			pub = strings.TrimSpace(m.UpstreamModel)
		}
		itemIn := modelChannelInput{
			PublicName:      pub,
			DisplayName:     m.DisplayName,
			ProviderType:    provider,
			ProviderID:      req.ProviderID,
			ChannelGroup:    req.ChannelGroup,
			SourceKind:      req.SourceKind,
			Protocol:        m.Protocol,
			UpstreamBaseURL: base,
			UpstreamModel:   m.UpstreamModel,
			APIKeyHeader:    req.APIKeyHeader,
			ProxyURL:        req.ProxyURL,
			TimeoutMS:       req.TimeoutMS,
			Priority:        req.Priority,
			Weight:          req.Weight,
			InputLimit:      m.InputLimit,
			OutputLimit:     m.OutputLimit,
			InputPrice:      m.InputPrice,
			CachedPrice:     m.CachedPrice,
			OutputPrice:     m.OutputPrice,
			InputPrice1M:    m.InputPrice1M,
			CachedPrice1M:   m.CachedPrice1M,
			OutputPrice1M:   m.OutputPrice1M,
			InputPriceMicro: inMic,
			CachedMicro:     caMic,
			OutputMicro:     outMic,
			WholesaleIn1M:   m.WholesaleInput1M,
			WholesaleCa1M:   m.WholesaleCached1M,
			WholesaleOut1M:  m.WholesaleOutput1M,
			WholesaleInMic:  whInMic,
			WholesaleCaMic:  whCaMic,
			WholesaleOutMic: whOutMic,
		}
		whIn, whCa, whOut, err := normalizeChannelInput(s, &itemIn, true)
		if err != nil {
			return err
		}
		if _, staticExists := s.modelRoute(itemIn.PublicName); staticExists {
			return fault{409, "MODEL_NAME_CONFLICT", "模型标识与平台已配置模型重复：" + itemIn.PublicName}
		}
		prio := int64(1)
		if itemIn.Priority != nil {
			prio = *itemIn.Priority
		}
		weight := int64(100)
		if itemIn.Weight != nil {
			weight = *itemIn.Weight
		}
		prepared = append(prepared, preparedRow{in: itemIn, whIn: whIn, whCa: whCa, whOut: whOut, prio: prio, weight: weight})
	}

	applyTx := func(tx *sql.Tx) (any, error) {
		var count int
		if err := tx.QueryRow("SELECT COUNT(*) FROM dynamic_model_channels WHERE tenant=$1", i.Tenant).Scan(&count); err != nil {
			return nil, err
		}
		if count+len(prepared) > maxModelRoutes*4 {
			return nil, fault{409, "CHANNEL_LIMIT_REACHED", "企业自定义模型渠道数量已达上限"}
		}
		now := time.Now().Unix()
		createdItems := make([]modelChannelView, 0, len(prepared))
		for _, p := range prepared {
			autoGrant := syncAutoGrant(req.AutoGrant, p.in.SourceKind)
			id := uuid.NewString()
			timeoutMS := defaultChannelTimeoutMS
			if p.in.TimeoutMS != nil {
				timeoutMS = *p.in.TimeoutMS
			}
			if _, err := tx.Exec(`INSERT INTO dynamic_model_channels
				(id,tenant,public_name,display_name,provider_type,protocol,upstream_base_url,upstream_model,api_key_enc,
				priority,weight,input_limit,output_limit,price_version,input_price,cached_price,output_price,
				wholesale_input_micro,wholesale_cached_micro,wholesale_output_micro,auto_grant,
				provider_id,channel_group,source_kind,api_key_header,custom_headers_enc,proxy_url,timeout_ms,
				processor,region,retention,enabled,created_at,updated_at)
				VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27,$28,$29,$30,$31,1,$32,$32)`,
				id, i.Tenant, p.in.PublicName, p.in.DisplayName, p.in.ProviderType, p.in.Protocol, p.in.UpstreamBaseURL, p.in.UpstreamModel, keyEnc,
				p.prio, p.weight, p.in.InputLimit, p.in.OutputLimit, p.in.PriceVersion, p.in.InputPrice, p.in.CachedPrice, p.in.OutputPrice,
				p.whIn, p.whCa, p.whOut, autoGrant,
				p.in.ProviderID, p.in.ChannelGroup, p.in.SourceKind, p.in.APIKeyHeader, headersEnc, p.in.ProxyURL, timeoutMS,
				p.in.Processor, p.in.Region, p.in.Retention, now); err != nil {
				return nil, err
			}
			clearDynamicRoutePauseInTx(r.Context(), tx, i.Tenant, p.in.PublicName)
			if err := grantDynamicModelWithAutoGrant(r.Context(), tx, i.Tenant, makeModelID(p.in.PublicName), autoGrant != 0); err != nil {
				return nil, err
			}
			if err := auditMutation(tx, w, i, "model_channel.create", "model_channel", id, p.in.PublicName,
				auditField("upstream", "", p.in.UpstreamBaseURL), auditField("protocol", "", p.in.Protocol)); err != nil {
				return nil, err
			}
			view := modelChannelView{
				ID: id, PublicName: p.in.PublicName, DisplayName: p.in.DisplayName,
				ProviderType: p.in.ProviderType, Protocol: p.in.Protocol, UpstreamBaseURL: p.in.UpstreamBaseURL, UpstreamModel: p.in.UpstreamModel,
				Priority: p.prio, Weight: p.weight, InputLimit: p.in.InputLimit, OutputLimit: p.in.OutputLimit,
				PriceVersion: p.in.PriceVersion, InputPrice: p.in.InputPrice, CachedPrice: p.in.CachedPrice, OutputPrice: p.in.OutputPrice,
				WholesaleInputMicro: p.whIn, WholesaleCachedMicro: p.whCa, WholesaleOutputMicro: p.whOut,
				ProviderID: p.in.ProviderID, ChannelGroup: p.in.ChannelGroup, SourceKind: p.in.SourceKind,
				APIKeyHeader: p.in.APIKeyHeader, HasCustomHeaders: headersEnc != "", ProxyURL: p.in.ProxyURL, TimeoutMS: timeoutMS,
			}
			createdItems = append(createdItems, buildChannelView(s, view, keyEnc, 1, autoGrant, now, now, now))
		}
		return map[string]any{"created": len(createdItems), "items": createdItems}, nil
	}

	if r.Header.Get("Idempotency-Key") != "" {
		digestPayload := req
		digestPayload.APIKey = ""
		return s.mutate(w, r, i, digestPayload, applyTx)
	}
	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err := s.lockPortal(r, tx, i); err != nil {
		return err
	}
	out, err := applyTx(tx)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	respond(w, 200, out)
	return nil
}
