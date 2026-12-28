package agent

import (
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/gofrs/flock"
	"github.com/google/uuid"
	"github.com/zalando/go-keyring"
)

type State struct {
	Portal, Device, Tenant, Member, PublicKey string
	TrustRoot                                 string                      `json:",omitempty"`
	AllowHTTP                                 bool                        `json:",omitempty"`
	ImportedProfile                           *protocol.OnboardingProfile `json:",omitempty"`
	TrustSequence                             int64
	TrustDigest                               string
	DeviceExpiry, ModelExpiry                 time.Time
	RevocationConfirmed                       bool   `json:",omitempty"`
	ReleasedDevice                            string `json:",omitempty"`
	Result                                    protocol.Validation
	Verification                              protocol.ValidationLayers
	HeartbeatSequence                         int64
	LastSample                                string
	ApprovedGateway                           string
	Sample                                    sampleProof
	DocumentSample                            *localSkillSample `json:",omitempty"`
	Release                                   string
	ReleaseSkills                             []string
	ReleaseConfigSHA, ReleaseSettingsSHA      string
	ManagedSandbox                            string
	SelfHosted                                bool                  `json:",omitempty"`
	DefaultModel                              string                `json:",omitempty"`
	CachedConnectors                          []ConnectorDescriptor `json:",omitempty"`
}
type Policy struct {
	protocol.RuntimePolicy
	Configuration      *protocol.ManagedConfiguration `json:"-"`
	Connectors         []ConnectorDescriptor          `json:"-"`
	ConfigPrecondition bool
	ExpectedConfig     *string
	trust              protocol.Trust
}

type Agent struct {
	skillSyncMu sync.Mutex
	autoSync    SkillAutoSyncer
	pairing     pairState
	opener      func(string) error
	office      officeSetup

	Dir              string
	HomeDir          string
	State            State
	Client           *http.Client
	Prompt           func(string) bool
	Output           io.Writer
	NoBrowser        bool
	AllowHTTPDefault bool
	lock             *flock.Flock
	stateLocation    string
}

var defaultConfigDir = configDir

func stateDirectory(dir string) (absolute, location string, err error) {
	location = "custom"
	if dir == "" {
		conf, lookupErr := defaultConfigDir()
		if lookupErr != nil {
			return "", "", lookupErr
		}
		dir = filepath.Join(conf, "YueWorkbench")
		location = "current_user"
	}
	absolute, err = filepath.Abs(dir)
	return absolute, location, err
}

func newAgentHTTPClient() *http.Client {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = currentAgentProxy().httpProxy()
	return &http.Client{Timeout: 45 * time.Second, Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
}

var makeAgentHTTPClient = newAgentHTTPClient

// OpenReadOnly never creates the state directory, acquires the writer lock,
// or runs recovery. Readers observe the last atomically persisted state.
func OpenReadOnly(dir string, out io.Writer) (*Agent, error) {
	absolute, location, err := stateDirectory(dir)
	if err != nil {
		return nil, err
	}
	a := &Agent{Dir: absolute, stateLocation: location, Output: out, Client: makeAgentHTTPClient()}
	if err := readJSON(a.stateFile(), &a.State); err != nil && !errors.Is(err, os.ErrNotExist) {
		a.Close()
		return nil, err
	}
	return a, nil
}

var ErrAgentBusy = errors.New("AGENT_BUSY: 已有部署器在同一用户目录中运行")

func Open(dir string, out io.Writer) (*Agent, error) {
	env := localEnvironment()
	if env.Result != "candidate" {
		return nil, fmt.Errorf("%s: %s", env.Code, env.Reason)
	}
	absolute, location, err := stateDirectory(dir)
	if err != nil {
		return nil, err
	}
	if err = os.MkdirAll(absolute, 0700); err != nil {
		return nil, err
	}
	a := &Agent{Dir: absolute, stateLocation: location, Output: out, Client: makeAgentHTTPClient()}
	a.lock = flock.New(filepath.Join(absolute, "agent.lock"))
	ok, err := a.lock.TryLock()
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, ErrAgentBusy
	}
	if err = readJSON(a.stateFile(), &a.State); err != nil && !errors.Is(err, os.ErrNotExist) {
		a.Close()
		return nil, err
	}
	if err = a.recoverUserBinding(); err != nil {
		a.Close()
		return nil, err
	}
	if err = a.recoverRuntime(context.Background()); err != nil {
		a.Close()
		return nil, err
	}
	if a.State.Tenant != "" {
		if err = a.recoverSkill(); err != nil {
			a.Close()
			return nil, err
		}
	}
	return a, nil
}
func (a *Agent) Close() {
	if a.Client != nil {
		a.Client.CloseIdleConnections()
	}
	if a.lock != nil {
		_ = a.lock.Close()
	}
}
func (a *Agent) stateFile() string { return filepath.Join(a.Dir, "device.json") }
func (a *Agent) save() error       { return writeJSON(a.stateFile(), a.State) }
func (a *Agent) workspace() string { return filepath.Join(a.Dir, "workspaces", a.State.Tenant) }
func (a *Agent) codexHome() string { return filepath.Join(a.Dir, "profiles", a.State.Tenant) }
func (a *Agent) userHomeDir() (string, error) {
	if strings.TrimSpace(a.HomeDir) != "" {
		return filepath.Clean(a.HomeDir), nil
	}
	if override := strings.TrimSpace(os.Getenv("YUE_HOME_DIR")); override != "" && filepath.IsAbs(override) {
		return filepath.Clean(override), nil
	}
	return os.UserHomeDir()
}
func (a *Agent) alias() string {
	name, err := os.Hostname()
	if err != nil || len(name) > 100 || strings.TrimSpace(name) == "" {
		return "YUE " + runtime.GOOS
	}
	return name
}

const keyService = "YUE 企业 AI 工作台"

func keyAccount(id, kind string) string { return id + ":" + kind }

func (a *Agent) credFallbackDir() string {
	if a.stateLocation == "current_user" {
		return ""
	}
	return a.Dir
}

func linuxFallbackCredPath(stateDir string) (string, error) {
	dir, _, err := stateDirectory(stateDir)
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "credentials.json"), nil
}

func loadToken(id, kind string) (string, error) { return loadTokenInDir("", id, kind) }
func storeToken(id, kind, value string) error   { return storeTokenInDir("", id, kind, value) }
func deleteToken(id, kind string) error         { return deleteTokenInDir("", id, kind) }
func (a *Agent) loadToken(id, kind string) (string, error) {
	return loadTokenInDir(a.credFallbackDir(), id, kind)
}
func (a *Agent) storeToken(id, kind, value string) error {
	return storeTokenInDir(a.credFallbackDir(), id, kind, value)
}
func (a *Agent) deleteToken(id, kind string) error {
	return deleteTokenInDir(a.credFallbackDir(), id, kind)
}

func fallbackCredentials(dir string) (string, map[string]string, error) {
	path, err := linuxFallbackCredPath(dir)
	if err != nil {
		return "", nil, err
	}
	raw, err := readRegularFileOptional(path)
	if err != nil {
		return "", nil, err
	}
	m := map[string]string{}
	if raw != nil {
		if err := json.Unmarshal(raw, &m); err != nil {
			return "", nil, err
		}
		if m == nil {
			return "", nil, errors.New("凭证文件格式错误")
		}
	}
	return path, m, nil
}

func loadTokenInDir(dir, id, kind string) (string, error) {
	value, err := keyring.Get(keyService, keyAccount(id, kind))
	if err == nil || runtime.GOOS != "linux" {
		return value, err
	}
	_, m, err := fallbackCredentials(dir)
	if err != nil {
		return "", err
	}
	value, ok := m[keyAccount(id, kind)]
	if !ok {
		return "", keyring.ErrNotFound
	}
	return value, nil
}

func storeTokenInDir(dir, id, kind, value string) error {
	err := keyring.Set(keyService, keyAccount(id, kind), value)
	if err == nil || runtime.GOOS != "linux" {
		return err
	}
	path, m, err := fallbackCredentials(dir)
	if err != nil {
		return err
	}
	m[keyAccount(id, kind)] = value
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return writeAtomic0600(path, data)
}

func deleteTokenInDir(dir, id, kind string) error {
	account := keyAccount(id, kind)
	err := keyring.Delete(keyService, account)
	if runtime.GOOS != "linux" {
		if errors.Is(err, keyring.ErrNotFound) {
			return nil
		}
		return err
	}
	// A fallback file may remain after the keyring becomes available again.
	path, m, err := fallbackCredentials(dir)
	if err != nil {
		return err
	}
	if _, ok := m[account]; !ok {
		return nil
	}
	delete(m, account)
	if len(m) == 0 {
		return os.Remove(path)
	}
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return writeAtomic0600(path, data)
}

type apiError struct {
	Status        int
	Code, Message string
}

func (e apiError) Error() string { return fmt.Sprintf("%s (%d) %s", e.Code, e.Status, e.Message) }
func (a *Agent) call(ctx context.Context, method, path, token string, input, output any) (int, error) {
	return a.callAccept(ctx, method, path, token, "application/json", input, output, nil)
}
func (a *Agent) callAccept(ctx context.Context, method, path, token, accept string, input, output any, headers *http.Header, requestHeaders ...http.Header) (int, error) {
	var body io.Reader
	if input != nil {
		b, err := json.Marshal(input)
		if err != nil {
			return 0, err
		}
		body = strings.NewReader(string(b))
	}
	req, err := http.NewRequestWithContext(ctx, method, a.State.Portal+path, body)
	if err != nil {
		return 0, err
	}
	if input != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("X-YUE-Client-Version", protocol.Version)
	req.Header.Set("Accept", accept)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for _, extra := range requestHeaders {
		for key, values := range extra {
			for _, value := range values {
				req.Header.Add(key, value)
			}
		}
	}
	response, err := a.Client.Do(req)
	if err != nil {
		return 0, err
	}
	defer response.Body.Close()
	if headers != nil {
		*headers = response.Header
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		var errorBody struct{ Code, Message string }
		_ = json.NewDecoder(io.LimitReader(response.Body, 64<<10)).Decode(&errorBody)
		return response.StatusCode, apiError{response.StatusCode, errorBody.Code, errorBody.Message}
	}
	if output == nil || response.StatusCode == 204 {
		return response.StatusCode, nil
	}
	return response.StatusCode, json.NewDecoder(io.LimitReader(response.Body, 72_000_000)).Decode(output)
}
func allowedURL(raw string, gateway bool) (string, error) {
	return allowedURLWithHTTP(raw, gateway, false)
}
func allowedURLWithHTTP(raw string, gateway, allowHTTP bool) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return "", errors.New("SERVER_URL_INVALID")
	}
	host := u.Hostname()
	if u.Scheme != "https" && !(u.Scheme == "http" && (allowHTTP || host == "localhost" || host == "127.0.0.1" || host == "::1")) {
		return "", errors.New("SERVER_TLS_REQUIRED: 企业地址必须使用 HTTPS")
	}
	if (!gateway && strings.TrimRight(u.Path, "/") != "") || (gateway && strings.TrimRight(u.Path, "/") != "/gateway/v1") {
		return "", errors.New("SERVER_URL_INVALID")
	}
	return strings.TrimRight(u.String(), "/"), nil
}
func (a *Agent) Bind(ctx context.Context, address string) error {
	return a.BindWithDeployment(ctx, address, "")
}

func (a *Agent) BindWithDeployment(ctx context.Context, address, code string) error {
	return a.bindInteractive(ctx, address, code, a.State.AllowHTTP, nil)
}

func (a *Agent) BindWithOptions(ctx context.Context, address, code string, allowHTTP bool) error {
	return a.bindInteractive(ctx, address, code, allowHTTP, nil)
}

func (a *Agent) bindInteractive(ctx context.Context, address, code string, allowHTTP bool, onCode func(userCode, verifyURL string)) error {
	if a.State.Device != "" {
		return errAlreadyBound
	}
	portal, err := allowedURLWithHTTP(address, false, allowHTTP)
	if err != nil {
		return err
	}
	gate, bindingPath, err := lockUserBinding()
	if err != nil {
		return err
	}
	defer gate.Close()
	binding, err := readUserBinding(bindingPath)
	if err != nil {
		return err
	}
	if binding.Device != "" {
		return errAlreadyBound
	}
	previous := a.State
	registered := false
	defer func() {
		if !registered {
			a.State = previous
		}
	}()
	a.State.AllowHTTP = allowHTTP
	if err = a.portalEndpoint(ctx, portal).deploymentError(); err != nil {
		return err
	}
	a.State = State{
		Portal:          portal,
		TrustRoot:       previous.TrustRoot,
		AllowHTTP:       allowHTTP,
		ImportedProfile: previous.ImportedProfile,
	}
	osName, build := platform()
	arch := runtime.GOARCH
	if arch == "amd64" {
		arch = "x64"
	}
	verifier := protocol.Token()
	var result protocol.DeviceAuthorization
	headers := make(http.Header)
	if code != "" {
		headers.Set(protocol.DeploymentCodeHeader, code)
	}
	_, err = a.callAccept(ctx, "POST", "/api/v1/device-authorizations", "", "application/json", map[string]string{
		"device_alias": a.alias(), "os": osName, "os_build": build, "arch": arch, "agent_version": protocol.Version,
		"code_challenge": protocol.Challenge(verifier), "code_challenge_method": "S256",
	}, &result, nil, headers)
	if err != nil {
		return err
	}
	canonical := portal + "/?authorize=" + url.QueryEscape(result.ID)
	if result.URL != canonical || result.Interval < 5 || result.Expires > 600 || result.Expires < 1 {
		return errors.New("DEVICE_AUTH_INVALID")
	}
	if onCode != nil {
		onCode(result.UserCode, canonical)
	}
	fmt.Fprintf(a.Output, "\n在工作台确认此设备\n%s\n验证码  %s\n\n", canonical, result.UserCode)
	if !a.NoBrowser {
		_ = openBrowser(canonical)
	}
	ctx, cancel := context.WithTimeout(ctx, time.Duration(result.Expires)*time.Second)
	defer cancel()
	tick := time.NewTicker(time.Duration(result.Interval) * time.Second)
	defer tick.Stop()
	quotaReported := false
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
		var device protocol.DeviceToken
		status, err := a.call(ctx, "POST", "/api/v1/device-authorizations/token", "", map[string]string{"device_code": result.DeviceCode, "code_verifier": verifier}, &device)
		if status == 429 {
			continue
		}
		if err != nil {
			var failure apiError
			if status == http.StatusConflict && errors.As(err, &failure) && failure.Code == protocol.DeviceLimitReached {
				if !quotaReported {
					fmt.Fprintln(a.Output, failure.Message)
					fmt.Fprintln(a.Output, "名额调整后，部署器会在本次授权有效期内继续尝试。")
					quotaReported = true
				}
				continue
			}
			return err
		}
		if device.Status == "pending" {
			continue
		}
		if device.Status != "authorized" || device.Scope != "device.manage" || len(device.Token) != 43 || !bindingID(device.Device) {
			return errors.New("DEVICE_TOKEN_INVALID")
		}
		a.State.Device = device.Device
		a.State.DeviceExpiry, err = time.Parse(time.RFC3339, device.Expiry)
		if err != nil {
			return err
		}
		p, err := a.policy(ctx, device.Token)
		if err != nil {
			return err
		}
		if !bindingID(p.Tenant) || !bindingID(p.Member) {
			return errBindingInvalid
		}
		if err = a.storeToken(a.State.Device, "device", device.Token); err != nil {
			return fmt.Errorf("KEYCHAIN_UNAVAILABLE: %w", err)
		}
		a.State.Tenant, a.State.Member, a.State.PublicKey = p.Tenant, p.Member, p.PublicKey
		a.State.SelfHosted = p.SelfHosted
		if p.Model != "" && p.Model != "yue-unconfigured" {
			a.State.DefaultModel = p.Model
		}
		a.State.TrustSequence, a.State.TrustDigest = p.trust.Sequence, p.trust.Digest
		binding = newUserBinding(a.Dir, a.State)
		if err = writeJSON(bindingPath, binding); err != nil {
			_ = a.deleteToken(a.State.Device, "device")
			return err
		}
		registered = true
		if err = a.save(); err != nil {
			return err
		}
		_, err = a.heartbeat(ctx, device.Token)
		return err
	}
}
func (a *Agent) policy(ctx context.Context, token string) (Policy, error) {
	var p Policy
	_, err := a.call(ctx, "GET", a.devicePath()+"/runtime-policy", token, nil, &p)
	if err != nil {
		return p, err
	}
	pub, err := protocol.DecodePublicKey(p.PublicKey)
	if err != nil || p.KeyID != protocol.SigningKeyID(pub) {
		return p, errors.New("POLICY_KEY_INVALID")
	}
	if _, e := uuid.Parse(p.Tenant); e != nil {
		return p, errors.New("POLICY_TENANT_INVALID")
	}
	if _, e := uuid.Parse(p.Member); e != nil {
		return p, errors.New("POLICY_MEMBER_INVALID")
	}
	if a.State.PublicKey != "" && (a.State.Tenant != p.Tenant || a.State.Member != p.Member) {
		return p, errors.New("POLICY_IDENTITY_CHANGED")
	}
	p.Gateway, err = allowedURLWithHTTP(p.Gateway, true, a.State.AllowHTTP)
	if err != nil {
		return p, err
	}
	if p.Version != protocol.Codex || p.Model == "" || p.Revision < 1 {
		return p, errors.New("POLICY_VERSION_UNSUPPORTED")
	}
	effectiveRoot := protocol.EmbeddedTrustRoot
	if effectiveRoot == "" {
		effectiveRoot = a.State.TrustRoot
	}
	if err = a.acceptTrust(&p, pub, effectiveRoot, time.Now()); err != nil {
		return p, err
	}
	if a.State.Tenant != "" {
		dirty := false
		if a.State.SelfHosted != p.SelfHosted {
			a.State.SelfHosted = p.SelfHosted
			dirty = true
		}
		if p.Model != "" && p.Model != "yue-unconfigured" && a.State.DefaultModel != p.Model {
			a.State.DefaultModel = p.Model
			dirty = true
		}
		if a.State.ApprovedGateway == "" {
			if gateway, cfgErr := a.configuredGateway(); cfgErr == nil && gateway == p.Gateway {
				a.State.ApprovedGateway = gateway
				dirty = true
			}
		}
		if dirty {
			if err = a.save(); err != nil {
				return p, err
			}
		}
	}
	return p, nil
}

func (a *Agent) acceptTrust(p *Policy, presented ed25519.PublicKey, root string, now time.Time) error {
	if root == "" && (p.Demo || (p.SelfHosted && a.State.AllowHTTP)) && p.TrustBundle == nil && a.State.TrustSequence == 0 {
		if a.State.PublicKey != "" && a.State.PublicKey != p.PublicKey {
			return errors.New("POLICY_IDENTITY_CHANGED")
		}
		p.trust.ActiveKey = presented
		p.trust.ArchiveKeys = []ed25519.PublicKey{presented}
		return nil
	}
	trustedRoot, err := protocol.DecodePublicKey(root)
	if err != nil || p.TrustBundle == nil {
		return protocol.ErrTrust
	}
	trust, err := p.TrustBundle.Verify(trustedRoot, a.State.Portal, now)
	if err != nil || !trust.ActiveKey.Equal(presented) || trust.Sequence < a.State.TrustSequence ||
		(trust.Sequence == a.State.TrustSequence && trust.Digest != a.State.TrustDigest) {
		return protocol.ErrTrust
	}
	if a.State.PublicKey != "" && trust.Sequence > a.State.TrustSequence {
		if a.State.TrustSequence == 0 {
			old, err := protocol.DecodePublicKey(a.State.PublicKey)
			if err != nil || !slices.ContainsFunc(trust.ArchiveKeys, func(key ed25519.PublicKey) bool { return key.Equal(old) }) {
				return protocol.ErrTrust
			}
		}
		previous := a.State
		a.State.PublicKey, a.State.TrustSequence, a.State.TrustDigest = p.PublicKey, trust.Sequence, trust.Digest
		if err = a.save(); err != nil {
			a.State = previous
			return err
		}
	}
	p.trust = trust
	return nil
}

func (p Policy) archiveKeys() []ed25519.PublicKey {
	if p.trust.Sequence > 0 && !p.trust.Current(time.Now()) {
		return nil
	}
	return p.trust.ArchiveKeys
}
func (a *Agent) devicePath() string { return "/api/v1/devices/" + a.State.Device }
func (a *Agent) deviceToken() (string, error) {
	if err := a.RequireCurrentBinding(); err != nil {
		return "", err
	}
	token, err := a.loadToken(a.State.Device, "device")
	if err != nil {
		return "", fmt.Errorf("KEYCHAIN_UNAVAILABLE: %w", err)
	}
	return token, nil
}
func (a *Agent) ensureModel(ctx context.Context, token string) error {
	if a.State.ModelExpiry.After(time.Now().Add(7 * 24 * time.Hour)) {
		if _, err := a.loadToken(a.State.Device, "model"); err == nil {
			return nil
		}
	}
	var result protocol.DeviceToken
	_, err := a.call(ctx, "POST", a.devicePath()+"/model-credentials", token, nil, &result)
	if err != nil {
		return err
	}
	exp, err := time.Parse(time.RFC3339, result.Expiry)
	if err != nil || result.Scope != "inference" || len(result.Token) != 43 {
		return errors.New("MODEL_TOKEN_INVALID")
	}
	if err = a.storeToken(a.State.Device, "model", result.Token); err != nil {
		return err
	}
	a.State.ModelExpiry = exp
	return a.save()
}
