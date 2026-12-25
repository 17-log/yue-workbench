package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/protocol"
)

func TestB5DeviceLoginFlowAndCompat(t *testing.T) {
	originalOpen, originalSleep := cliOpenBrowser, cliPollSleep
	t.Cleanup(func() { cliOpenBrowser, cliPollSleep = originalOpen, originalSleep })
	t.Setenv("YUE_AGENT_NO_BROWSER", "")
	const verification = "https://demo.example.org/?authorize=test"
	const code = "ABCD1234"
	var delays []time.Duration
	opens, polls := 0, 0
	cliOpenBrowser = func(url string) error {
		if url != verification {
			t.Fatal(url)
		}
		opens++
		return nil
	}
	cliPollSleep = func(ctx context.Context, d time.Duration) error { delays = append(delays, d); return ctx.Err() }
	var challenge, denied string
	bootstrapStatus := 200
	var stderr bytes.Buffer
	f := newCLIHandlerFixture(t, false, func(w http.ResponseWriter, r *http.Request) {
		var in cliObject
		if r.Method == "POST" {
			if err := json.NewDecoder(r.Body).Decode(&in); err != nil || r.Header.Get("Authorization") != "" {
				t.Fatal(err)
			}
		}
		switch r.URL.Path {
		case "/api/v1/client/device-login":
			polls = 0
			challenge = fieldText(in, "code_challenge")
			osName, arch := cliPlatform()
			if len(challenge) != 43 || in["code_challenge_method"] != "S256" || in["os"] != osName || in["arch"] != arch || !strings.HasPrefix(fieldText(in, "client_name"), "YUE CLI Scoped · ") || !reflect.DeepEqual(in["scopes"], []any{"skills:read", "budget:read"}) {
				t.Fatal(in)
			}
			w.WriteHeader(201)
			fmt.Fprintf(w, `{"device_code":"private-device","user_code":%q,"verification_url":%q,"interval":2,"expires_in":600}`, code, verification)
		case "/api/v1/client/device-login/token":
			polls++
			if !strings.Contains(stderr.String(), verification) || !strings.Contains(stderr.String(), code) || in["device_code"] != "private-device" || protocol.Challenge(fieldText(in, "code_verifier")) != challenge {
				t.Fatal(in, stderr.String())
			}
			if denied != "" {
				w.WriteHeader(map[string]int{"ACCESS_DENIED": 403, "SCOPE_EXCEEDS_ROLE": 403, "DEVICE_LOGIN_EXPIRED": 410, "UNAUTHORIZED": 401}[denied])
				fmt.Fprintf(w, `{"code":%q,"details":{"not_allowed":["ops:read"]}}`, denied)
				return
			}
			switch polls {
			case 1:
				fmt.Fprint(w, `{"status":"pending","retry_after":4}`)
				return
			case 2:
				w.WriteHeader(429)
				fmt.Fprint(w, `{"code":"SLOW_DOWN"}`)
				return
			case 3:
			default:
				t.Fatal("unexpected poll")
			}
		case "/api/v1/client/login":
			if in["code"] != "login-code" && (in["account"] != "mei" || in["password"] != "pw" || in["client_name"] != "terminal" || !reflect.DeepEqual(in["scopes"], []any{"budget:read"})) {
				t.Fatal(in)
			}
		case "/api/v1/client/bootstrap":
			if r.Header.Get("Authorization") != "Bearer "+cliKey || r.Method != "GET" {
				t.Fatal("bootstrap auth")
			}
			w.WriteHeader(bootstrapStatus)
			fmt.Fprint(w, `{"user":{"username":"mei"},"tenant":{"name":"企业"},"default_model":"demo","key":{"id":"key","prefix":"test","scope_mode":"scoped","scopes":["budget:read","profile:read"],"expires_at":"2030-01-01T00:00:00Z"}}`)
			return
		default:
			t.Fatal(r.URL)
		}
		fmt.Fprintf(w, `{"status":"approved","api_key":%q,"key_prefix":"test","scope_mode":"scoped","scopes":["budget:read","profile:read"],"expires_at":"2030-01-01T00:00:00Z","user":{"username":"mei"}}`, cliKey)
	})
	run := func(exit int, args ...string) cliObject {
		t.Helper()
		stderr.Reset()
		delays = nil
		var out bytes.Buffer
		got := RunCLI(t.Context(), append(args, "--scopes", "skills:read,budget:read", "--json"), CLIOptions{StateDir: f.a.Dir, HomeDir: f.home, Stdout: &out, Stderr: &stderr})
		var result cliObject
		if got != exit || json.Unmarshal(out.Bytes(), &result) != nil || !strings.Contains(stderr.String(), verification) || !strings.Contains(stderr.String(), code) || strings.Contains(out.String()+stderr.String(), cliKey) || strings.Contains(out.String()+stderr.String(), "private-device") {
			t.Fatalf("%d %s %s", got, &out, &stderr)
		}
		return result
	}
	got := run(0, "auth", "login", "--portal", waveOrigin)
	if opens != 1 || !slices.Equal(delays, []time.Duration{2 * time.Second, 4 * time.Second, 9 * time.Second}) || got["model"] != "demo" || got["minted_by"] != "device_login" {
		t.Fatal(got, opens, delays)
	}
	s, err := f.a.LoadDirectSession()
	if err != nil || s.MintedBy != "device_login" || s.ScopeMode != "scoped" || s.KeyExpiresAt != "2030-01-01T00:00:00Z" || !slices.Equal(s.Scopes, []string{"budget:read", "profile:read"}) || strings.Contains(waveRead(t, f.a.directSessionFile()), cliKey) {
		t.Fatal(s, err)
	}
	bootstrapStatus = 503
	if got = run(0, "login", "--no-browser", "--compact"); opens != 1 || got["minted_by"] != "device_login" || !f.a.HasDirectSession() {
		t.Fatal(got)
	}
	t.Setenv("YUE_AGENT_NO_BROWSER", "1")
	for _, denied = range []string{"ACCESS_DENIED", "SCOPE_EXCEEDS_ROLE", "DEVICE_LOGIN_EXPIRED", "UNAUTHORIZED"} {
		got = run(2, "auth", "login")
		if got["code"] != denied || polls != 1 || opens != 1 {
			t.Fatal(got, polls, opens)
		}
		if denied == "SCOPE_EXCEEDS_ROLE" && (got["details"] == nil || got["hint"] != "请求的权限超出当前角色允许范围，请联系企业管理员。") {
			t.Fatal(got)
		}
	}
	bootstrapStatus = 200
	if got = f.json(t, 0, "login", "--account", "mei", "--password", "pw", "--scopes", "budget:read", "--client-name", "terminal", "--json"); got["minted_by"] != "password" {
		t.Fatal(got)
	}
	if got = f.json(t, 0, "auth", "login", "--code", "login-code", "--json"); got["minted_by"] != "password" {
		t.Fatal(got)
	}
	if got = f.json(t, 0, "login", "--api-key", cliKey, "--json"); got["minted_by"] != "api_key" {
		t.Fatal(got)
	}
	f.json(t, 1, "auth", "login", "--api-key", cliKey, "--scopes", "skills:read", "--json")
	f.json(t, 1, "login", "--api-key", cliKey, "--scopes=", "--json")
	f.json(t, 1, "login", "--api-key=", "--json")
	denied = ""
	bootstrapStatus = 401
	if got = run(2, "auth", "login"); got["code"] != "UNAUTHORIZED" || f.a.HasDirectSession() {
		t.Fatal("invalid minted credential retained", got)
	}
	if cleanCLIClientName("\n"+strings.Repeat("团\t", 90)) != strings.Repeat("团", 80) {
		t.Fatal("invalid client name")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if sleepWithContext(ctx, time.Minute) != context.Canceled {
		t.Fatal("poll ignored cancellation")
	}
}

func TestB6WhoamiAndMe(t *testing.T) {
	unlimited := false
	f := newCLIHandlerFixture(t, true, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/client/bootstrap":
			fmt.Fprintf(w, `{"user":{"id":"u","username":"zhang","display_name":"张三","department_name":"销售","role":"member"},"tenant":{"name":"X"},"key":{"id":"k","name":"device","prefix":"prefix","scope_mode":"full","created_at":"then"},"quota":{"unlimited":%t,"remaining_micro_cny":12300000}}`, unlimited)
		case "/api/v1/client/cli-release":
			if d, ok := r.Context().Deadline(); !ok || time.Until(d) > 3*time.Second {
				t.Error("missing update timeout")
			}
			fmt.Fprint(w, `{"ok":true,"configured":false}`)
		default:
			t.Fatal(r.URL)
		}
	})
	before := waveRead(t, f.a.directSessionFile())
	full := f.json(t, 0, "whoami", "--json")
	token := full["token"].(cliObject)
	if len(full) != 6 || len(token) != 8 || len(full["user"].(cliObject)) != 6 || len(full["tenant"].(cliObject)) != 2 || token["id"] != "k" || token["created_at"] != "then" || token["scopes"] == nil || token["allowed_models"] == nil || full["budget"].(cliObject)["remaining_micro"] != float64(12300000) {
		t.Fatal(full)
	}
	compact := f.json(t, 0, "me", "--compact")
	if !reflect.DeepEqual(compact, cliObject{"ok": true, "user": "张三", "department": "销售", "role": "member", "tenant": "X", "scopes": []any{}, "expires_at": "", "remaining": "¥12.30"}) {
		t.Fatal(compact)
	}
	unlimited = true
	if got := f.json(t, 0, "whoami", "--json", "--compact"); got["remaining"] != "不限额" {
		t.Fatal(got)
	}
	if got := f.json(t, 0, "auth", "status", "--json"); got["logged_in"] != true || len(got["token"].(cliObject)) != 4 || len(got["update"].(cliObject)) != 5 || before != waveRead(t, f.a.directSessionFile()) {
		t.Fatal(got)
	}
	f.json(t, 0, "logout", "--json")
	if got := f.json(t, 0, "auth", "status", "--json"); got["logged_in"] != false || got["token"] != nil || len(got) != 7 {
		t.Fatal(got)
	}
	for _, cmd := range []string{"whoami", "me"} {
		if got := f.json(t, 2, cmd, "--json"); got["code"] != "DIRECT_NOT_LOGGED_IN" {
			t.Fatal(got)
		}
	}
}

func TestB7InsufficientScopeAndDoctor(t *testing.T) {
	const hint = "yue auth login --scopes budget:read,profile:read,skills:read"
	failUpdate := false
	f := newCLIHandlerFixture(t, true, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/client/bootstrap":
			io.WriteString(w, `{"key":{"scope_mode":"scoped","scopes":["profile:read","skills:read"]}}`)
		case "/api/v1/client/budget", "/api/v1/client/connectors":
			w.WriteHeader(403)
			fmt.Fprintf(w, `{"code":"INSUFFICIENT_SCOPE","message":"缺少权限","details":{"required_scope":"budget:read","granted_scopes":["profile:read","skills:read"],"role_allows":true,"hint":%q}}`, hint)
		case "/api/v1/client/usage":
			w.WriteHeader(400)
			io.WriteString(w, `{"code":"INVALID_SCOPE","details":{"unknown":["admin:write"]}}`)
		case "/gateway/v1/models":
			w.WriteHeader(401)
		case "/api/v1/client/cli-release":
			if failUpdate {
				w.WriteHeader(503)
				return
			}
			io.WriteString(w, `{"ok":true,"configured":true,"available":true,"version":"9.0.0"}`)
		default:
			t.Fatal(r.URL)
		}
	})
	for _, code := range []string{"INSUFFICIENT_SCOPE", "INVALID_SCOPE", "SCOPE_EXCEEDS_ROLE"} {
		if authFailure(parseDirectHTTPError(403, []byte(fmt.Sprintf(`{"code":%q}`, code)))) {
			t.Fatal(code)
		}
	}
	if got := f.json(t, 2, "budget", "--json"); got["code"] != "INSUFFICIENT_SCOPE" || got["hint"] != hint || got["required_scope"] != "budget:read" || got["role_allows"] != true || len(got["granted_scopes"].([]any)) != 2 {
		t.Fatal(got)
	}
	if got := f.json(t, 1, "usage", "--compact"); got["code"] != "INVALID_SCOPE" || got["details"] == nil || got["hint"] != "权限参数无效，请运行 yue discover --json 查看可用权限。" {
		t.Fatal(got)
	}
	doc := f.json(t, 0, "doctor", "--json")
	if doc["auth"].(cliObject)["auth_valid"] != true || doc["healthy"] != true {
		t.Fatal(doc)
	}
	warnings, updates := 0, 0
	for _, v := range doc["issues"].([]any) {
		m := v.(cliObject)
		switch m["code"] {
		case "AUTH_EXPIRED", "GATEWAY_UNAVAILABLE", "BUDGET_UNAVAILABLE", "CONNECTORS_UNAVAILABLE":
			t.Fatal(m)
		case "SCOPE_MISSING":
			if m["severity"] != "warn" {
				t.Fatal(m)
			}
			if m["hint"] == hint {
				warnings++
			}
		case "CLI_UPDATE_AVAILABLE":
			updates++
		}
	}
	if warnings != 2 || updates != 1 || !strings.Contains(fmt.Sprint(doc["issues"]), "gateway:invoke") {
		t.Fatal(doc)
	}
	failUpdate = true
	for _, cmd := range []string{"doctor", "status", "auth status"} {
		got := f.json(t, 0, append(strings.Fields(cmd), "--json")...)
		if got["update"].(cliObject)["code"] != "UPDATE_CHECK_FAILED" || got["healthy"] == false {
			t.Fatal(got)
		}
	}
}

func TestB8AuthLogoutRevocation(t *testing.T) {
	for _, tc := range []struct {
		by            string
		offline, call bool
	}{
		{"device_login", false, true}, {"password", false, true}, {"api_key", false, false}, {"", false, false}, {"device_login", true, true},
	} {
		t.Run(fmt.Sprint(tc.by, tc.offline), func(t *testing.T) {
			calls := 0
			f := newCLIHandlerFixture(t, true, func(w http.ResponseWriter, r *http.Request) {
				calls++
				if r.Method != "POST" || r.URL.Path != "/api/v1/client/logout" || r.Header.Get("Authorization") != "Bearer "+cliKey {
					t.Fatal(r.URL)
				}
				if d, ok := r.Context().Deadline(); !ok || time.Until(d) > 5*time.Second {
					t.Fatal("missing timeout")
				}
				if tc.offline {
					w.WriteHeader(503)
					return
				}
				io.WriteString(w, `{"ok":true,"revoked":true}`)
			})
			s, err := f.a.LoadDirectSession()
			if err != nil {
				t.Fatal(err)
			}
			s.MintedBy = tc.by
			if err := f.a.SaveDirectSession(s); err != nil {
				t.Fatal(err)
			}
			got := f.json(t, 0, "auth", "logout", "--json")
			if got["server_revoked"] != (tc.call && !tc.offline) || calls > 1 || (calls == 1) != tc.call || f.a.HasDirectSession() {
				t.Fatal(got, calls)
			}
			if _, err := os.Stat(f.a.directSessionFile()); !os.IsNotExist(err) {
				t.Fatal(err)
			}
			if key, _ := f.a.loadToken(s.KeyRef, directAPIKeyKind); key != "" {
				t.Fatal("credential retained")
			}
		})
	}
}
