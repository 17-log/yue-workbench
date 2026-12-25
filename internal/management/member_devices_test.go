package management

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

func TestMemberDeviceQuotaAppliesAtConfirmationAndIssuance(t *testing.T) {
	s := openTestServer(t, Config{Demo: true, Mode: "all", DataDir: t.TempDir()})
	adminCode, outsiderCode, memberCode := protocol.Token(), protocol.Token(), protocol.Token()
	if err := s.Bootstrap("Quota tenant", "Administrator", adminCode, 0); err != nil {
		t.Fatal(err)
	}
	if err := s.Bootstrap("Outside tenant", "Outside administrator", outsiderCode, 0); err != nil {
		t.Fatal(err)
	}
	var tenant string
	if err := s.DB.QueryRow("SELECT id FROM tenants WHERE name='Quota tenant'").Scan(&tenant); err != nil {
		t.Fatal(err)
	}
	member := uuid.NewString()
	execFixture(t, s.DB, "INSERT INTO members(id,tenant,name,role,login) VALUES($1,$2,'Employee','member',$3)",
		member, tenant, protocol.SHA([]byte(memberCode)))
	host := httptest.NewServer(s.Handler())
	defer host.Close()
	s.Config.PublicURL, s.Config.GatewayURL = host.URL, host.URL
	anonymous := host.Client()
	login := func(account, code string) *http.Client {
		t.Helper()
		c := *anonymous
		c.Jar, _ = cookiejar.New(nil)
		requestPreview(t, &c, host.URL, "POST", "/preview/login", "", map[string]string{"account": account, "code": code}, 200, nil)
		return &c
	}
	admin := login("administrator", adminCode)
	employee := login("Employee", memberCode)
	outside := login("Outside administrator", outsiderCode)
	const ownPath = "/api/v1/me/device-limit"
	adminPath := "/api/v1/tenant/members/" + member + "/device-limit"
	get := func(path string, client *http.Client) memberDeviceQuota {
		t.Helper()
		var q memberDeviceQuota
		requestPreview(t, client, host.URL, "GET", path, "", nil, 200, &q)
		return q
	}
	change := func(client *http.Client, limit int, version int64, status int) {
		t.Helper()
		requestPreviewKey(t, client, host.URL, "PATCH", adminPath, "", uuid.NewString(),
			map[string]any{"device_limit": limit, "reason": "quota fixture"}, status, nil, map[string]string{"If-Match": fmt.Sprintf(`"%d"`, version)})
	}
	quota := get(adminPath, admin)
	if quota.Limit != 2 || quota.Active != 0 || quota.Maximum != maximumMemberDevices {
		t.Fatalf("default quota %+v", quota)
	}
	requestPreview(t, employee, host.URL, "GET", adminPath, "", nil, 403, nil)
	requestPreview(t, outside, host.URL, "GET", adminPath, "", nil, 404, nil)
	change(employee, 3, quota.Version, 403)
	change(outside, 3, quota.Version, 404)
	change(admin, maximumMemberDevices+1, quota.Version, 400)

	type authorization struct {
		ID, UserCode, DeviceCode, Verifier string
	}
	begin := func(code string) authorization {
		t.Helper()
		verifier := protocol.Token()
		headers := map[string]string{}
		if code != "" {
			headers[protocol.DeploymentCodeHeader] = code
		}
		var a protocol.DeviceAuthorization
		requestPreviewKey(t, anonymous, host.URL, "POST", "/api/v1/device-authorizations", "", uuid.NewString(),
			map[string]string{"device_alias": "Quota fixture", "os": "windows", "arch": "x64", "os_build": "26100.4349",
				"agent_version": protocol.Version, "code_challenge_method": "S256", "code_challenge": protocol.Challenge(verifier)}, 201, &a, headers)
		return authorization{a.ID, a.UserCode, a.DeviceCode, verifier}
	}
	confirm := func(a authorization, status int) string {
		t.Helper()
		return requestPreview(t, employee, host.URL, "POST", "/api/v1/device-authorizations/confirm", "",
			map[string]string{"authorization_id": a.ID, "user_code": a.UserCode, "decision": "approve"}, status, nil)
	}
	const tokenPath = "/api/v1/device-authorizations/token"
	parameters := func(a authorization) map[string]string {
		return map[string]string{"device_code": a.DeviceCode, "code_verifier": a.Verifier}
	}
	bind := func(a authorization) protocol.DeviceToken {
		t.Helper()
		confirm(a, 200)
		var result protocol.DeviceToken
		requestPreview(t, anonymous, host.URL, "POST", tokenPath, "", parameters(a), 200, &result)
		return result
	}
	first := bind(begin(""))
	bind(begin(""))
	third := begin("")
	if body := confirm(third, 409); !strings.Contains(body, protocol.DeviceLimitReached) {
		t.Fatal("confirmation did not explain quota")
	}
	if q := get(ownPath+"?authorization_id="+third.ID, employee); q.Active != 2 || q.CanBind {
		t.Fatalf("third pending device did not observe the quota: %+v", q)
	}
	change(admin, 3, quota.Version, 200)
	change(admin, 4, quota.Version, 409)
	bind(third)
	if q := get(ownPath, employee); q.Limit != 3 || q.Active != 3 || q.CanBind {
		t.Fatalf("raising the quota did not permit the third binding: %+v", q)
	}

	change(admin, 4, get(adminPath, admin).Version, 200)
	var started struct{ Code string }
	requestPreview(t, employee, host.URL, "POST", "/api/v1/deployment-attempts", "",
		map[string]string{"slot": uuid.NewString(), "target": "windows-x64"}, 200, &started)
	report := protocol.DeploymentPrecheck{OS: "windows", Arch: "x64", Build: "26100.4349", Agent: protocol.Version, Result: "candidate"}
	requestPreview(t, anonymous, host.URL, "POST", "/api/v1/deployment-precheck", started.Code, report, 200, nil)
	provisional := bind(begin(started.Code))
	change(admin, 1, get(adminPath, admin).Version, 200)
	requestPreview(t, anonymous, host.URL, "GET", "/api/v1/devices/"+first.Device+"/runtime-policy", first.Token, nil, 200, nil)
	retry := begin(started.Code)
	if q := get(ownPath+"?authorization_id="+retry.ID, employee); q.Active != 4 || !q.CanBind {
		t.Fatalf("an unobserved binding could not replace its own provisional device: %+v", q)
	}
	bind(retry)
	requestPreview(t, anonymous, host.URL, "GET", "/api/v1/devices/"+provisional.Device+"/runtime-policy", provisional.Token, nil, 401, nil)
	if q := get(ownPath, employee); q.Active != 4 || q.Limit != 1 {
		t.Fatalf("lowering limit or recovering a binding changed existing devices: %+v", q)
	}

	// Both applicants can confirm before a credential claims the last slot.
	change(admin, 5, get(adminPath, admin).Version, 200)
	attempts := []authorization{begin(""), begin("")}
	results := make(chan int, len(attempts))
	for _, a := range attempts {
		confirm(a, 200)
	}
	for _, a := range attempts {
		go func(a authorization) {
			resp, err := anonymous.Post(host.URL+tokenPath, "application/json", strings.NewReader(j(parameters(a))))
			if err != nil {
				results <- 0
				return
			}
			defer resp.Body.Close()
			var result struct{ Code string }
			if json.NewDecoder(resp.Body).Decode(&result) != nil || resp.StatusCode == 409 && result.Code != protocol.DeviceLimitReached {
				results <- 0
				return
			}
			results <- resp.StatusCode
		}(a)
	}
	statuses := map[int]int{<-results: 1}
	statuses[<-results]++
	if statuses[200] != 1 || statuses[409] != 1 || get(ownPath, employee).Active != 5 {
		t.Fatalf("concurrent issuance exceeded quota: %+v", statuses)
	}
	var auditCount int
	if err := s.DB.QueryRow("SELECT COUNT(*) FROM audit WHERE tenant=$1 AND action='member.device_limit' AND target=$2 AND detail='quota fixture'",
		tenant, member).Scan(&auditCount); err != nil || auditCount != 4 {
		t.Fatalf("successful changes were not audited once: %d, %v", auditCount, err)
	}
}
