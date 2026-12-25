package management

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/17-log/yue-workbench/internal/ledger"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

func TestDesktopSampleRegistrationAndBillingScope(t *testing.T) {
	s := openTestServer(t, Config{Mode: "all", Demo: true, Model: "test-model", InputLimit: 8192, OutputLimit: 1024,
		DataDir: t.TempDir(), Price: ledger.Price{ID: "sample", Input: "2.50", Cached: "0.25", Output: "10.00"}})
	_, device, model := setUpUpstreamTenant(t, s, 100000)
	otherDevice, deviceToken, otherToken, otherModel := uuid.NewString(), protocol.Token(), protocol.Token(), protocol.Token()
	if _, err := s.DB.Exec("UPDATE devices SET token=$1 WHERE id=$2", protocol.SHA([]byte(deviceToken)), device); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`INSERT INTO devices(id,tenant,member,alias,os,build,arch,agent,token,expires)
		SELECT $1,tenant,member,'other device',os,build,arch,agent,$2,expires FROM devices WHERE id=$3`,
		otherDevice, protocol.SHA([]byte(otherToken)), device); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec(`INSERT INTO model_credentials(token,device,expires)
		SELECT $1,id,expires FROM devices WHERE id=$2`, protocol.SHA([]byte(otherModel)), otherDevice); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(s.Handler())
	defer server.Close()
	s.Config.PublicURL, s.Config.GatewayURL = server.URL, server.URL
	client := server.Client()
	run := uuid.NewString()
	registration := "/gateway/v1/desktop-samples/" + run
	settlement := "/gateway/v1/sample-runs/" + run + "/usage"
	request := map[string]any{"model": "test-model", "stream": false, "input": []any{
		map[string]any{"type": "message", "role": "user", "content": []map[string]string{
			{"type": "input_text", "text": "合成文本\n" + protocol.DesktopSamplePrefix + run + "\n"},
		}},
		map[string]any{"type": "message", "role": "user", "content": []map[string]string{
			{"type": "input_text", "text": "<skill>\n<name>yue-meeting-notes</name>\n<path>fixture/SKILL.md</path>\nInstructions\n</skill>"},
		}},
		map[string]string{"type": "function_call_output", "call_id": "call_fixture", "output": "fixture response"},
	}}
	send := func(token string, want int) {
		t.Helper()
		requestPreview(t, client, server.URL, "POST", "/gateway/v1/responses", token, request, want, nil)
	}
	send(model, http.StatusForbidden)
	requestPreview(t, client, server.URL, "PUT", registration, model, nil, http.StatusUnauthorized, nil)
	for range 2 {
		requestPreview(t, client, server.URL, "PUT", registration, deviceToken, nil, http.StatusNoContent, nil)
	}
	send(otherModel, http.StatusForbidden)
	send(model, http.StatusOK)
	var receipt protocol.SampleUsage
	requestPreview(t, client, server.URL, "GET", settlement, deviceToken, nil, http.StatusOK, &receipt)
	if !receipt.Ready() || receipt.Count != 1 || receipt.Charge != "150" {
		t.Fatalf("desktop sample usage %+v", receipt)
	}
	var desktopReceipt protocol.SampleUsage
	requestPreview(t, client, server.URL, "GET", registration+"/usage", deviceToken, nil, http.StatusOK, &desktopReceipt)
	if !desktopReceipt.Ready() || desktopReceipt.Count != 1 || desktopReceipt.Charge != "150" || desktopReceipt.Model != "" {
		t.Fatalf("unexpected dedicated desktop receipt: %+v", desktopReceipt)
	}
	requestPreview(t, client, server.URL, "GET", settlement, otherToken, nil, http.StatusNotFound, nil)
	if _, err := s.DB.Exec("UPDATE desktop_sample_runs SET expires=0 WHERE device=$1", device); err != nil {
		t.Fatal(err)
	}
	requestPreview(t, client, server.URL, "PUT", registration, deviceToken, nil, http.StatusNoContent, nil)
	send(model, http.StatusForbidden)
	requestPreview(t, client, server.URL, "PUT", "/gateway/v1/desktop-samples/"+uuid.NewString(), deviceToken, nil, http.StatusNoContent, nil)
	send(model, http.StatusForbidden)
	request["input"] = append(request["input"].([]any), map[string]string{"role": "user", "content": "actual use without marker"})
	send(model, http.StatusOK)
	requestPreview(t, client, server.URL, "GET", settlement, deviceToken, nil, http.StatusOK, &receipt)
	if receipt.Count != 1 {
		t.Fatalf("an untagged request changed the prior sample: %+v", receipt)
	}
}
