package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/17-log/yue-workbench/internal/artifactstore"
	"github.com/17-log/yue-workbench/internal/edition"
	"github.com/17-log/yue-workbench/internal/ledger"
	"github.com/17-log/yue-workbench/internal/management"
	"github.com/17-log/yue-workbench/internal/signing"
	"github.com/17-log/yue-workbench/protocol"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func envOrDefault(name, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(name)); value != "" {
		return value
	}
	return fallback
}

func parseShutdownTimeout(raw string) (time.Duration, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 30 * time.Second, nil
	}
	if _, err := strconv.ParseInt(raw, 10, 64); err == nil {
		raw += "s"
	}
	timeout, err := time.ParseDuration(raw)
	if err != nil || timeout <= 0 {
		return 0, errors.New("shutdown timeout must be a positive duration or number of seconds")
	}
	return timeout, nil
}

func run() error {
	addr := flag.String("listen", envOrDefault("YUE_LISTEN", "127.0.0.1:8780"), "listen address")
	public := flag.String("public-url", envOrDefault("YUE_PUBLIC_URL", "http://127.0.0.1:8780"), "public management origin")
	gateway := flag.String("gateway-url", strings.TrimSpace(os.Getenv("YUE_GATEWAY_URL")), "public model gateway origin")
	data := flag.String("data-dir", envOrDefault("YUE_DATA_DIR", ".yue-data"), "database and local service state directory")
	dbDriver := flag.String("db-driver", strings.TrimSpace(os.Getenv("YUE_DB_DRIVER")), "database driver: sqlite or postgres")
	dsnFlag := flag.String("dsn", strings.TrimSpace(os.Getenv("YUE_DSN")), "PostgreSQL connection string")
	flag.Lookup("dsn").DefValue = "" // Keep credentials out of help and flag errors.
	shutdownFlag := flag.String("shutdown-timeout", envOrDefault("YUE_SHUTDOWN_TIMEOUT", "30s"), "HTTP drain timeout (duration or seconds)")
	downloads := flag.String("downloads", "dist", "installer directory")
	mode := flag.String("mode", "all", "all, management, or gateway")
	demo := flag.Bool("demo", false, "enable the synthetic demonstration model")
	editionFlag := flag.String("edition", os.Getenv("YUE_EDITION"), "edition profile: community or enterprise (defaults to build tag)")
	brandName := flag.String("brand-name", os.Getenv("YUE_BRAND_NAME"), "display brand name for portal and onboarding")
	billingMode := flag.String("billing-mode", os.Getenv("YUE_BILLING_MODE"), "billing mode: metering_only or prepaid_ledger")
	currency := flag.String("currency", os.Getenv("YUE_CURRENCY"), "display currency: CNY or USD")
	seedSkills := flag.String("seed-skills", os.Getenv("YUE_SEED_SKILLS"), "initial skill seeding policy: none, en, zh, or bilingual")
	channelsFile := flag.String("channels-file", os.Getenv("YUE_CHANNELS_FILE"), "optional JSON/YAML file of model channels to bootstrap idempotently")
	selfHosted := flag.Bool("self-hosted", envBool("YUE_SELF_HOSTED"), "legacy alias for -edition=community (single-tenant self-hosted mode)")
	trustProxy := flag.Bool("trust-proxy", envBool("YUE_TRUST_PROXY"), "allow HTTP listen on non-loopback address behind an HTTPS reverse proxy")
	autoInit := flag.Bool("auto-init", envBool("YUE_AUTO_INIT"), "automatically bootstrap the initial enterprise on first start when database is empty")
	billingLab := flag.Bool("billing-lab", false, "allow billing integration tests on loopback without synchronous PostgreSQL")
	init := flag.Bool("init", false, "create a preview tenant and exit")
	finance := flag.String("add-finance", "", "add a separate finance account scoped to this tenant ID and exit")
	releaseOperator := flag.String("add-release-operator", "", "add a separate release account scoped to this tenant ID and exit")
	supportOperator := flag.String("add-support-operator", "", "add a scoped support account for this tenant ID and exit")
	tenantOperator := flag.String("add-tenant-operator", "", "add an operator with platform tenant provisioning permission and exit")
	pricingOperator := flag.String("add-pricing-operator", "", "add a separated pricing operator and exit")
	reconcile := flag.Bool("reconcile", false, "reconcile the wallet database and exit")

	cert := flag.String("tls-cert", "", "server TLS certificate")
	key := flag.String("tls-key", "", "server TLS key")
	flag.Parse()
	shutdownTimeout, err := parseShutdownTimeout(*shutdownFlag)
	if err != nil {
		return err
	}
	driver := strings.ToLower(strings.TrimSpace(*dbDriver))
	postgresURL := strings.TrimSpace(os.Getenv("YUE_DATABASE_URL"))
	dsnVal := strings.TrimSpace(*dsnFlag)
	switch driver {
	case "":
		if postgresURL == "" && (strings.HasPrefix(dsnVal, "postgres://") || strings.HasPrefix(dsnVal, "postgresql://")) {
			postgresURL = dsnVal
		}
	case "postgres", "postgresql":
		if postgresURL == "" {
			postgresURL = dsnVal
		}
		if postgresURL == "" {
			return errors.New("YUE_DB_DRIVER=postgres requires YUE_DATABASE_URL or YUE_DSN")
		}
	case "sqlite":
		postgresURL = ""
	default:
		return errors.New("invalid YUE_DB_DRIVER value (expected sqlite or postgres)")
	}
	if *mode != "all" && *mode != "management" && *mode != "gateway" {
		return errors.New("invalid server mode")
	}
	if strings.TrimSpace(*editionFlag) != "" {
		if _, ok := edition.ParseKind(*editionFlag); !ok {
			return errors.New("invalid -edition value (expected community or enterprise)")
		}
	}
	var caps edition.Capabilities
	if *demo && strings.TrimSpace(*editionFlag) == "" && !*selfHosted && strings.TrimSpace(os.Getenv("YUE_EDITION")) == "" {
		caps = edition.ForKind(edition.Enterprise)
	} else {
		caps = edition.Resolve(*editionFlag, *selfHosted)
	}
	effectiveSelfHosted := *selfHosted || (caps.Edition == edition.Community && !*demo)
	effectiveBrand := strings.TrimSpace(*brandName)
	if effectiveBrand == "" {
		effectiveBrand = caps.DefaultBrandName
	}
	effectiveBillingMode := edition.NormalizeBillingMode(*billingMode, caps.BillingModeDefault)
	effectiveCurrency := edition.NormalizeCurrency(*currency, caps.DefaultCurrency)
	effectiveSeedSkills := strings.TrimSpace(*seedSkills)
	if effectiveSeedSkills == "" && !*demo && !caps.SeedDemoSkills {
		effectiveSeedSkills = "none"
	}
	host, _, err := net.SplitHostPort(*addr)
	if err != nil {
		return err
	}
	parsedHost := net.ParseIP(host)
	loopback := parsedHost != nil && parsedHost.IsLoopback()
	wildcardBind := host == "" || (parsedHost != nil && parsedHost.IsUnspecified())
	allowLoopbackOrigin := loopback || wildcardBind
	allowLANHTTP := effectiveSelfHosted && envBool("YUE_ALLOW_LAN_HTTP")
	*public = strings.TrimRight(*public, "/")
	if !validOrigin(*public, allowLoopbackOrigin, allowLANHTTP) {
		return errors.New("public URL requires HTTPS, except on the local loopback interface (or YUE_ALLOW_LAN_HTTP=true in self-hosted mode)")
	}
	if *gateway == "" {
		*gateway = *public
	}
	*gateway = strings.TrimRight(*gateway, "/")
	if !validOrigin(*gateway, allowLoopbackOrigin, allowLANHTTP) {
		return errors.New("gateway URL is invalid")
	}
	if *billingLab && (!loopback || !loopbackOrigin(*public) || !loopbackOrigin(*gateway)) {
		return errors.New("billing lab mode requires loopback listening and loopback public URLs")
	}
	wildcardLoopbackOnly := wildcardBind && loopbackOrigin(*public) && loopbackOrigin(*gateway)
	if !loopback && !wildcardLoopbackOnly && !*trustProxy && !allowLANHTTP && (*cert == "" || *key == "") {
		return errors.New("external listen address requires TLS certificate/key, or -trust-proxy behind a TLS reverse proxy")
	}
	model := os.Getenv("YUE_MODEL")
	upstream := os.Getenv("YUE_UPSTREAM_RESPONSES")
	var secret string
	if *mode != "management" || *demo {
		secret = os.Getenv("YUE_UPSTREAM_KEY")
	}
	countInput := false
	if enabled := os.Getenv("YUE_UPSTREAM_COUNT_INPUT"); enabled != "" {
		countInput, err = strconv.ParseBool(enabled)
		if err != nil || (countInput && (*demo || upstream == "")) {
			return errors.New("input counting requires an explicitly configured live HTTPS Responses route")
		}
	}
	inputLimit, outputLimit := int64(8192), int64(1024)
	price := ledger.Price{ID: "demo-cny-1", Input: "2.50", Cached: "0.25", Output: "10.00"}
	if *demo {
		if upstream != "" || secret != "" || model != "" {
			return errors.New("demo mode uses its own synthetic model, disable upstream variables")
		}
		model = "yue-demo-text"
	} else {
		if model == "" {
			model = "yue-unconfigured"
		}
		if upstream != "" {
			u, e := url.Parse(upstream)
			if e != nil || (u.Scheme != "https" && !(effectiveSelfHosted && u.Scheme == "http")) || u.Hostname() == "" || u.User != nil || u.Fragment != "" {
				return errors.New("configure a valid HTTPS upstream Responses endpoint")
			}
			if *mode != "management" && secret == "" {
				return errors.New("the model gateway requires YUE_UPSTREAM_KEY")
			}
			price = ledger.Price{ID: os.Getenv("YUE_PRICE_VERSION"), Input: os.Getenv("YUE_INPUT_PRICE"), Cached: os.Getenv("YUE_CACHED_PRICE"), Output: os.Getenv("YUE_OUTPUT_PRICE")}
			inputLimit, err = strconv.ParseInt(os.Getenv("YUE_CERTIFIED_INPUT_LIMIT"), 10, 64)
			if err != nil || inputLimit < 1 {
				return errors.New("set the certified maximum input tokens")
			}
			outputLimit, err = strconv.ParseInt(os.Getenv("YUE_CERTIFIED_OUTPUT_LIMIT"), 10, 64)
			if err != nil || outputLimit < 1 {
				return errors.New("set the certified maximum output tokens")
			}
			if _, err = price.Charge(ledger.Usage{}, false); err != nil || price.ID == "" {
				return errors.New("configure an immutable price label and all rates")
			}
		}
	}
	var oidcConfig *management.OIDCConfig
	if issuer := os.Getenv("YUE_OIDC_ISSUER"); issuer != "" && *mode != "gateway" {
		oidcConfig = &management.OIDCConfig{Issuer: issuer, ClientID: os.Getenv("YUE_OIDC_CLIENT_ID"), ClientSecret: os.Getenv("YUE_OIDC_CLIENT_SECRET")}
	}

	var smtpConfig *management.SMTPConfig
	if host := os.Getenv("YUE_SMTP_HOST"); host != "" && *mode != "gateway" {
		tlsMode := os.Getenv("YUE_SMTP_TLS_MODE")
		if tlsMode != "" && tlsMode != "starttls" && tlsMode != "implicit" {
			return errors.New("YUE_SMTP_TLS_MODE must be starttls or implicit")
		}
		implicit := tlsMode == "implicit"
		port := 587
		if implicit {
			port = 465
		}
		if value := os.Getenv("YUE_SMTP_PORT"); value != "" {
			port, err = strconv.Atoi(value)
			if err != nil {
				return errors.New("YUE_SMTP_PORT must be numeric")
			}
		}
		smtpConfig = &management.SMTPConfig{Host: host, Port: port, From: os.Getenv("YUE_SMTP_FROM"), User: os.Getenv("YUE_SMTP_USER"), Password: os.Getenv("YUE_SMTP_PASSWORD"), ImplicitTLS: implicit}
	}

	var s3Config *artifactstore.S3Config
	if endpoint := os.Getenv("YUE_S3_ENDPOINT"); endpoint != "" && *mode != "gateway" {
		s3Config = &artifactstore.S3Config{Endpoint: endpoint, Bucket: os.Getenv("YUE_S3_BUCKET"),
			AccessKey: os.Getenv("YUE_S3_ACCESS_KEY"), SecretKey: os.Getenv("YUE_S3_SECRET_KEY"), Region: os.Getenv("YUE_S3_REGION")}
	}
	var signingConfig management.SigningConfig
	if *mode != "gateway" {
		signingConfig = management.SigningConfig{
			Required: !*demo && caps.RequireExternalSigning && !effectiveSelfHosted, Root: os.Getenv("YUE_TRUST_ROOT"), BundleFile: os.Getenv("YUE_SIGNING_TRUST_FILE"),
			DemoSeedFile: os.Getenv("YUE_DEMO_SIGNING_SEED_FILE"),
			Transit: signing.TransitConfig{
				Address: os.Getenv("YUE_TRANSIT_ADDRESS"), KeyName: os.Getenv("YUE_TRANSIT_KEY"),
				TokenFile: os.Getenv("YUE_TRANSIT_TOKEN_FILE"),
			},
		}
		if version := os.Getenv("YUE_TRANSIT_KEY_VERSION"); version != "" {
			signingConfig.Transit.KeyVersion, err = strconv.Atoi(version)
			if err != nil || signingConfig.Transit.KeyVersion < 1 {
				return errors.New("YUE_TRANSIT_KEY_VERSION must be a positive integer")
			}
		}
	}
	modelRoutes, err := management.ReadModelRoutes(os.Getenv("YUE_MODEL_ROUTES_FILE"))
	if err != nil {
		return err
	}
	bootstrapChannels, err := management.ReadBootstrapChannels(*channelsFile)
	if err != nil {
		return err
	}
	s, err := management.Open(management.Config{
		CLIReleaseDir: strings.TrimSpace(os.Getenv("YUE_CLI_RELEASE_DIR")),
		PublicURL:     *public, GatewayURL: *gateway, DataDir: *data, Downloads: *downloads,
		DownloadsSHA256: os.Getenv("YUE_DOWNLOADS_SHA256"),
		Mode:            *mode, PostgresURL: postgresURL, Demo: *demo, SelfHosted: effectiveSelfHosted, TrustProxy: *trustProxy, AllowLANHTTP: allowLANHTTP, Model: model, Upstream: upstream, UpstreamKey: secret,
		HideTenantWholesaleCost: !effectiveSelfHosted || envBool("YUE_HIDE_WHOLESALE_COST"),
		RequireDurableBilling:   !*demo && !*billingLab && caps.RequireDurablePG && !effectiveSelfHosted,
		InputLimit:              inputLimit, OutputLimit: outputLimit, Price: price, ModelRoutes: modelRoutes,
		ProcessingOperator: os.Getenv("YUE_PROCESSING_OPERATOR"),
		PrimaryProcessing: management.ModelProcessing{
			Processor: os.Getenv("YUE_MODEL_PROCESSOR"), Region: os.Getenv("YUE_MODEL_PROCESSING_REGION"),
			Retention: os.Getenv("YUE_MODEL_PROVIDER_RETENTION"),
		},
		OIDC: oidcConfig, BootstrapEmail: os.Getenv("YUE_ADMIN_EMAIL"), SMTP: smtpConfig, S3: s3Config,
		MeteringSource: os.Getenv("YUE_METERING_SOURCE"), MeteringKey: os.Getenv("YUE_METERING_KEY"),
		CountUpstreamInput: countInput,
		Signing:            signingConfig,
		Edition:            string(caps.Edition),
		Caps:               caps,
		BrandName:          effectiveBrand,
		BillingMode:        effectiveBillingMode,
		Currency:           effectiveCurrency,
		SeedSkills:         effectiveSeedSkills,
	})
	if err != nil {
		return err
	}
	defer s.Close()
	account := s.Ledger()
	if *reconcile {
		bad, err := account.Reconcile(context.Background())
		if err != nil {
			return err
		}
		fmt.Printf("待核对并暂停收费的企业  %d\n", bad)
		return nil
	}
	if *finance != "" {
		if oidcConfig != nil {
			return s.AddFinanceEmail(*finance, os.Getenv("YUE_FINANCE_NAME"), os.Getenv("YUE_FINANCE_EMAIL"))
		}
		return s.AddFinance(*finance, os.Getenv("YUE_FINANCE_NAME"), os.Getenv("YUE_FINANCE_CODE"))
	}

	if *releaseOperator != "" {
		return s.AddReleaseOperator(*releaseOperator, os.Getenv("YUE_RELEASE_OPERATOR_NAME"),
			os.Getenv("YUE_RELEASE_OPERATOR_CODE"), os.Getenv("YUE_RELEASE_OPERATOR_EMAIL"))
	}

	if *supportOperator != "" {
		return s.AddSupportOperator(*supportOperator, os.Getenv("YUE_SUPPORT_OPERATOR_NAME"),
			os.Getenv("YUE_SUPPORT_OPERATOR_CODE"), os.Getenv("YUE_SUPPORT_OPERATOR_EMAIL"))
	}

	if *tenantOperator != "" {
		return s.AddTenantOperator(*tenantOperator, os.Getenv("YUE_TENANT_OPERATOR_NAME"),
			os.Getenv("YUE_TENANT_OPERATOR_CODE"), os.Getenv("YUE_TENANT_OPERATOR_EMAIL"))
	}

	if *pricingOperator != "" {
		return s.AddPricingOperator(*pricingOperator, os.Getenv("YUE_PRICING_OPERATOR_NAME"),
			os.Getenv("YUE_PRICING_OPERATOR_CODE"), os.Getenv("YUE_PRICING_OPERATOR_EMAIL"))
	}

	runBootstrap := func() error {
		if *mode == "gateway" {
			return errors.New("use management or all mode for bootstrap")
		}
		password := os.Getenv("YUE_BOOTSTRAP_CODE")
		generated := password == "" && oidcConfig == nil
		if generated {
			password = protocol.Token()
		}
		name, admin := os.Getenv("YUE_TENANT_NAME"), os.Getenv("YUE_ADMIN_NAME")
		if name == "" {
			if effectiveSelfHosted && !*demo {
				name = effectiveBrand
			} else {
				name = "YUE 试点企业"
			}
		}
		if admin == "" {
			admin = "工作台管理员"
		}
		var funds int64
		if *demo {
			funds = 10_000_000
		} else if effectiveSelfHosted {
			if raw := strings.TrimSpace(os.Getenv("YUE_INITIAL_CREDIT_CNY")); raw != "" {
				yuan, parseErr := strconv.ParseInt(raw, 10, 64)
				if parseErr != nil || yuan < 0 || yuan > 10_000_000 {
					return errors.New("YUE_INITIAL_CREDIT_CNY must be an integer between 0 and 10000000")
				}
				funds = yuan * 1_000_000
			} else if effectiveBillingMode != "metering_only" {
				funds = 100_000_000_000 // ¥100,000.00 default internal prepaid quota unless overridden
			}
		}
		if err = s.Bootstrap(name, admin, password, funds); err != nil {
			return err
		}
		if generated {
			fmt.Println("初始管理员登录码", password)
		}
		fmt.Println("工作台", *public)
		if root := s.TrustRoot(); root != "" {
			fmt.Println("企业信任根", root)
		}
		return nil
	}
	if *init {
		if err := runBootstrap(); err != nil {
			return err
		}
		if len(bootstrapChannels) > 0 {
			if added, syncErr := s.SyncBootstrapChannels(context.Background(), bootstrapChannels); syncErr != nil {
				return syncErr
			} else if added > 0 {
				fmt.Printf("已导入 %d 条声明式模型渠道\n", added)
			}
		}
		return nil
	}
	if *autoInit && *mode != "gateway" {
		hasTenant, checkErr := s.HasAnyTenant(context.Background())
		if checkErr != nil {
			return checkErr
		}
		if !hasTenant {
			if err := runBootstrap(); err != nil {
				return err
			}
		}
	}
	if len(bootstrapChannels) > 0 && *mode != "gateway" {
		if added, syncErr := s.SyncBootstrapChannels(context.Background(), bootstrapChannels); syncErr != nil {
			return syncErr
		} else if added > 0 {
			log.Printf("YUE bootstrapped %d model channel(s) from %s", added, *channelsFile)
		}
	}
	if *mode != "management" {
		startup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		bad, checkErr := account.Reconcile(startup)
		cancel()
		if checkErr != nil {
			return errors.New("cannot verify the billing ledger before opening the gateway")
		}
		if bad > 0 {
			log.Printf("YUE gateway starts with %d accounts paused by reconciliation", bad)
		}
	}
	server := &http.Server{Addr: *addr, Handler: s.Handler(), ReadHeaderTimeout: 8 * time.Second, IdleTimeout: 60 * time.Second}
	sigCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	bgCtx, bgCancel := context.WithCancel(context.Background())
	var bgWG sync.WaitGroup
	if *mode != "gateway" {
		bgWG.Go(func() { s.RunManagementMaintenance(bgCtx) })
	}
	if *mode != "management" {
		bgWG.Go(func() {
			tick := time.NewTicker(time.Minute)
			defer tick.Stop()
			cycle := 0
			var lastReview ledger.ReviewAges
			for {
				if err := account.Sweep(bgCtx, time.Now()); err != nil && bgCtx.Err() == nil {
					log.Print("YUE wallet sweep failed")
				}
				if backlog, err := account.ReviewBacklog(bgCtx, time.Now()); bgCtx.Err() == nil {
					if err != nil {
						log.Print("YUE usage review queue check failed")
					} else {
						if (backlog != lastReview || cycle%60 == 0) && (backlog.Warning > 0 || backlog.Escalated > 0) {
							log.Printf("YUE usage reviews awaiting action: warning=%d escalated=%d", backlog.Warning, backlog.Escalated)
						}
						lastReview = backlog
					}
				}
				if cycle > 0 && cycle%60 == 0 {
					if bad, err := account.Reconcile(bgCtx); bgCtx.Err() == nil && (err != nil || bad > 0) {
						log.Printf("YUE reconciliation found %d paused accounts", bad)
					}
				}
				cycle++
				select {
				case <-bgCtx.Done():
					return
				case <-tick.C:
				}
			}
		})
	}
	watchStop := make(chan struct{})
	shutdownDone := make(chan error, 1)
	go func() {
		select {
		case <-sigCtx.Done():
			drainCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
			defer cancel()
			shutdownDone <- server.Shutdown(drainCtx)
		case <-watchStop:
			shutdownDone <- nil
		}
	}()
	log.Printf("YUE %s · edition=%s · billing=%s · %s · %s", protocol.ProductVersion, caps.Edition, effectiveBillingMode, *mode, *public)
	if effectiveSelfHosted {
		log.Print("YUE community/self-hosted mode is active")
	}
	if *billingLab {
		log.Print("YUE billing lab mode is active")
	}
	if *cert != "" && *key != "" {
		err = server.ListenAndServeTLS(*cert, *key)
	} else {
		err = server.ListenAndServe()
	}
	closed := errors.Is(err, http.ErrServerClosed)
	if !closed {
		close(watchStop)
	}
	// Shutdown closes listeners before active requests finish using the pools.
	shutdownErr := <-shutdownDone
	bgCancel()
	bgWG.Wait()
	if closed {
		return shutdownErr
	}
	return err
}

func envBool(name string) bool {
	v, err := strconv.ParseBool(strings.TrimSpace(os.Getenv(name)))
	return err == nil && v
}
func validOrigin(value string, loopback, allowLANHTTP bool) bool {
	u, err := url.Parse(value)
	if err != nil || u.Host == "" || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	if u.Scheme == "http" && (allowLANHTTP || (loopback && isLoopbackHost(u.Hostname()))) {
		return true
	}
	return false
}

func loopbackOrigin(value string) bool {
	u, err := url.Parse(value)
	return err == nil && isLoopbackHost(u.Hostname())
}

func isLoopbackHost(host string) bool {
	return host == "localhost" || net.ParseIP(host).IsLoopback()
}
