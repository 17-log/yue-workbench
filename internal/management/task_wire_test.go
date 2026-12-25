package management

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/internal/ledger"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/dlclark/regexp2"
	"github.com/google/uuid"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"go.yaml.in/yaml/v3"
)

type contractRegexp struct{ *regexp2.Regexp }

func (r contractRegexp) MatchString(s string) bool {
	match, _ := r.Regexp.MatchString(s)
	return match
}

func validateDeviceContract(t *testing.T) func(string, string) {
	t.Helper()
	file, err := os.Open(filepath.Join("..", "..", "testdata", "contracts", "openapi.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	var spec map[string]any
	if err = yaml.NewDecoder(file).Decode(&spec); err != nil {
		t.Fatal(err)
	}
	c := jsonschema.NewCompiler()
	c.AssertFormat()
	c.UseRegexpEngine(func(pattern string) (jsonschema.Regexp, error) {
		re, err := regexp2.Compile(pattern, regexp2.ECMAScript)
		if err != nil {
			return nil, err
		}
		re.MatchTimeout = time.Second
		return contractRegexp{re}, nil
	})
	const uri = "urn:yue:provided-openapi"
	if err = c.AddResource(uri, map[string]any{"$schema": "https://json-schema.org/draft/2020-12/schema", "components": spec["components"]}); err != nil {
		t.Fatal(err)
	}
	return func(name, raw string) {
		t.Helper()
		s, err := c.Compile(uri + "#/components/schemas/" + name)
		if err != nil {
			t.Fatal(err)
		}
		obj, err := jsonschema.UnmarshalJSON(strings.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		if err = s.Validate(obj); err != nil {
			t.Fatalf("%s did not match the supplied schema: %v\n%s", name, err, raw)
		}
	}
}

func TestDevicePolicyAndLeaseMatchProvidedContract(t *testing.T) {
	check := validateDeviceContract(t)
	s := openTestServer(t, Config{Mode: "all", Demo: true, DataDir: t.TempDir(), Model: "workbench-test", Price: ledger.Price{ID: "test", Input: "1", Cached: "1", Output: "1"}})
	code := protocol.Token()
	if err := s.Bootstrap("Wire contract", "Employee", code, 0); err != nil {
		t.Fatal(err)
	}
	h := httptest.NewServer(s.Handler())
	defer h.Close()
	s.Config.PublicURL, s.Config.GatewayURL = h.URL, h.URL
	portal := *h.Client()
	portal.Jar, _ = cookiejar.New(nil)
	requestPreview(t, &portal, h.URL, "POST", "/preview/login", "", map[string]string{"account": "employee", "code": code}, 200, nil)
	var tenant, member string
	if err := s.DB.QueryRow("SELECT tenant,id FROM members WHERE role='admin'").Scan(&tenant, &member); err != nil {
		t.Fatal(err)
	}
	device, token, otherToken := uuid.NewString(), protocol.Token(), protocol.Token()
	for i, id := range []string{device, uuid.NewString()} {
		credential := []string{token, otherToken}[i]
		if _, err := s.DB.Exec(`INSERT INTO devices(id,tenant,member,alias,os,build,arch,agent,token,expires) VALUES($1,$2,$3,'Test','windows','26100','x64',$4,$5,$6)`,
			id, tenant, member, protocol.Version, protocol.SHA([]byte(credential)), time.Now().Add(time.Hour).Unix()); err != nil {
			t.Fatal(err)
		}
	}
	path := "/api/v1/devices/" + device
	deviceCall := func(method, suffix, credential string, body any, status int, result any) string {
		t.Helper()
		return requestPreviewKey(t, h.Client(), h.URL, method, suffix, credential, uuid.NewString(), body, status, result, map[string]string{"Accept": "application/json"})
	}
	var policy protocol.DevicePolicy
	check("DevicePolicy", deviceCall(http.MethodGet, path+"/policy", token, nil, 200, &policy))
	if policy.Revision <= 0 || len(policy.Models) != 1 || policy.Models[0] != makeModelID(s.Config.Model) || policy.Release != nil || policy.Configuration != nil || len(policy.Skills) != 0 {
		t.Fatalf("unexpected policy references: %+v", policy)
	}
	var same protocol.DevicePolicy
	deviceCall(http.MethodGet, path+"/policy", token, nil, 200, &same)
	if same.Revision != policy.Revision {
		t.Fatal("repeated policy read changed revision")
	}
	deviceCall(http.MethodGet, path+"/policy", otherToken, nil, 404, nil)
	deviceCall(http.MethodPost, path+"/tasks/lease", token, nil, 400, nil)
	for _, bad := range []any{
		map[string]any{"supported_schema_versions": []int{1, 1}},
		map[string]any{"supported_schema_versions": []int{1}, "wait_seconds": 26},
		map[string]any{"supported_schema_versions": []int{1}, "wait_seconds": nil},
	} {
		deviceCall(http.MethodPost, path+"/tasks/lease", token, bad, 400, nil)
	}
	deviceCall(http.MethodPost, path+"/tasks/lease", token, map[string]any{"supported_schema_versions": []int{2}, "wait_seconds": 0}, 422, nil)
	one := 1
	start := time.Now()
	deviceCall(http.MethodPost, path+"/tasks/lease", token, protocol.TaskLeaseInput{Wait: &one, Versions: []int{1}}, 204, nil)
	if time.Since(start) < 900*time.Millisecond {
		t.Fatal("empty long poll returned without waiting")
	}

	var version string
	if err := s.DB.QueryRow("SELECT v.id FROM skill_versions v JOIN skills s ON s.id=v.skill WHERE s.tenant=$1 ORDER BY s.slug LIMIT 1", tenant).Scan(&version); err != nil {
		t.Fatal(err)
	}
	enqueue := func(action string, payload map[string]string) string {
		t.Helper()
		var response struct {
			ID string `json:"task_id"`
		}
		requestPreview(t, &portal, h.URL, http.MethodPost, path+"/tasks", "", map[string]any{"action": action, "reason": "contract test", "payload": payload}, 200, &response)
		return response.ID
	}
	taskID := enqueue("install_skill", map[string]string{"skill_version_id": version})
	zero := 0
	immediate := protocol.TaskLeaseInput{Wait: &zero, Versions: []int{1}}
	var signed protocol.TaskLease
	check("TaskLease", deviceCall(http.MethodPost, path+"/tasks/lease", token, immediate, 200, &signed))
	binding := protocol.DeviceBinding(device, member, protocol.SHA([]byte(token)))
	verify := func(lease protocol.TaskLease, userBinding string) (protocol.Task, error) {
		return lease.Verify(s.signer.PublicKey(), userBinding, device, tenant, member, time.Now())
	}
	task, err := verify(signed, binding)
	if err != nil || task.ID != taskID || task.PolicyRevision != policy.Revision || task.Skill != version || !task.CompareSkill || task.ExpectedDigest != nil {
		t.Fatalf("incorrect signed command or context: %+v %v", task, err)
	}
	if _, err = verify(signed, protocol.DeviceBinding(device, member, protocol.SHA([]byte(otherToken)))); err == nil {
		t.Fatal("task verified under another enrollment")
	}
	changed := signed
	changed.Generation++
	if _, err = verify(changed, binding); err == nil {
		t.Fatal("changed unsigned lease generation was accepted")
	}
	changed = signed
	changed.Expiry = protocol.TaskTimestamp(task.LeaseUntil - 1)
	if _, err = verify(changed, binding); err == nil {
		t.Fatal("changed unsigned lease deadline was accepted")
	}
	var reformatted bytes.Buffer
	if err = json.Indent(&reformatted, signed.Envelope.Payload, "", "  "); err != nil {
		t.Fatal(err)
	}
	changed = signed
	changed.Envelope.Payload = reformatted.Bytes()
	if _, err = verify(changed, binding); err != nil {
		t.Fatalf("equivalent JSON formatting changed the signature: %v", err)
	}
	tampered := json.RawMessage(`{"skill_version_id":"` + version + `","expected_current_digest":null,"unexpected":true}`)
	changed, err = protocol.SignTaskLease(context.Background(), task, binding, tampered, s.signer)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = verify(changed, binding); err == nil {
		t.Fatal("a valid signature authorized an unrecognized payload field")
	}
	check("TaskRenewResult", deviceCall(http.MethodPost, "/api/v1/tasks/"+taskID+"/renew", token, map[string]int{"lease_generation": task.Generation}, 200, nil))
	requestPreview(t, &portal, h.URL, http.MethodPatch, "/api/v1/tenant/model-grants", "", map[string]any{"allowed": false, "reason": "contract test"}, 200, nil)
	var updated protocol.DevicePolicy
	check("DevicePolicy", deviceCall(http.MethodGet, path+"/policy", token, nil, 200, &updated))
	if updated.Revision != policy.Revision+1 || len(updated.Models) != 0 {
		t.Fatalf("model grant did not update policy: %+v", updated)
	}
	deviceCall(http.MethodPost, "/api/v1/tasks/"+taskID+"/renew", token, map[string]int{"lease_generation": task.Generation}, 409, nil)
	if _, err = s.DB.Exec("UPDATE tasks SET status='succeeded' WHERE id=$1", taskID); err != nil {
		t.Fatal(err)
	}
	legacyID := enqueue("validate_sample", map[string]string{})
	deviceCall(http.MethodPost, path+"/tasks/lease", token, immediate, 409, nil)
	var generation int
	if err = s.DB.QueryRow("SELECT generation FROM tasks WHERE id=$1", legacyID).Scan(&generation); err != nil || generation != 0 {
		t.Fatalf("contract response leased an incompatible task: %d %v", generation, err)
	}
	var legacy protocol.Lease
	requestPreview(t, h.Client(), h.URL, http.MethodPost, path+"/tasks/lease", token, nil, 200, &legacy)
	if task, err = legacy.Verify(s.signer.PublicKey(), device); err != nil || task.ID != legacyID {
		t.Fatalf("old lease failed: %+v %v", task, err)
	}
	if _, err = s.DB.Exec("UPDATE tasks SET status='succeeded' WHERE id=$1", legacyID); err != nil {
		t.Fatal(err)
	}
	runtimeID := enqueue("validate_sample", map[string]string{})
	requestPreviewKey(t, h.Client(), h.URL, http.MethodPost, path+"/tasks/lease", token, uuid.NewString(),
		immediate, 200, &legacy, map[string]string{"Accept": protocol.RuntimeTaskAccept})
	if task, err = legacy.Verify(s.signer.PublicKey(), device); err != nil || task.ID != runtimeID {
		t.Fatalf("negotiated runtime task failed: %+v %v", task, err)
	}
	var runtime protocol.RuntimePolicy
	requestPreview(t, h.Client(), h.URL, http.MethodGet, path+"/policy", token, nil, 200, &runtime)
	if runtime.KeyID == "" || runtime.Revision != 0 {
		t.Fatal("old policy format was lost")
	}
}
