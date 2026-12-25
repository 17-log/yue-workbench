package management

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/17-log/yue-workbench/internal/ledger"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

func TestTLSResponsesForwardingAndUnknownUsage(t *testing.T) {
	var forwarded atomic.Int64
	secret := protocol.Token()
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		forwarded.Add(1)
		var body struct {
			Model  string
			Stream bool
			Store  *bool
			Limit  int `json:"max_output_tokens"`
			Input  string
		}
		err := json.NewDecoder(r.Body).Decode(&body)
		if err != nil || r.URL.Path != "/responses" || r.Header.Get("Authorization") != "Bearer "+secret ||
			body.Model != "synthetic-provider" || body.Store == nil || *body.Store || body.Limit != 15 {
			http.Error(w, "invalid forwarded request", 400)
			return
		}
		usage := `{"input_tokens":30,"input_tokens_details":{"cached_tokens":5},"output_tokens":8,"output_tokens_details":{"reasoning_tokens":2},"total_tokens":38}`
		if body.Input == "uncertified cache charge" {
			usage = `{"input_tokens":30,"input_tokens_details":{"cached_tokens":5,"cache_write_tokens":10},"output_tokens":8,"total_tokens":38}`
		}
		completed := fmt.Sprintf(`{"object":"response","id":"resp_fixture","model":"synthetic-provider","status":"completed","output":[],"usage":%s}`, usage)
		if !body.Stream {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, completed)
			return
		}
		if r.Header.Get("Accept") != "text/event-stream" {
			http.Error(w, "missing sse accept", 400)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"object\":\"response\",\"id\":\"resp_fixture\",\"model\":\"synthetic-provider\",\"status\":\"in_progress\"}}\n\n")
		fmt.Fprint(w, "event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"item\":{\"type\":\"function_call\"}}\n\n")
		if body.Input != "truncate" {
			fmt.Fprintf(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":%s}\n\n", completed)
		}
	}))
	defer upstream.Close()
	s := openTestServer(t, Config{Mode: "all", DataDir: t.TempDir(), Model: "synthetic-provider", Upstream: upstream.URL + "/responses",
		UpstreamKey: secret, InputLimit: 120, OutputLimit: 15, Price: ledger.Price{ID: "provider-certified-fixture", Input: "2.50", Cached: "0.25", Output: "10.00"}})
	s.upstreamHTTP = upstream.Client()
	tenant, _, modelToken := setUpUpstreamTenant(t, s, 10000)
	local := httptest.NewServer(s.Handler())
	defer local.Close()
	const path = "/gateway/v1/responses"
	makeInput := func(text string, stream bool) map[string]any {
		return map[string]any{"model": "synthetic-provider", "input": text, "stream": stream, "store": true, "max_output_tokens": 100}
	}
	bad := makeInput("synthetic input", true)
	bad["tools"] = []map[string]any{{"type": "namespace", "tools": []map[string]string{{"type": "web_search"}}}}
	requestPreview(t, local.Client(), local.URL, "POST", path, modelToken, bad, 400, nil)
	bad = makeInput("synthetic input", true)
	bad["include"] = []string{"file_search_call.results"}
	requestPreview(t, local.Client(), local.URL, "POST", path, modelToken, bad, 400, nil)
	if forwarded.Load() != 0 {
		t.Fatal("unapproved features reached upstream")
	}
	stream := makeInput("synthetic tool turn", true)
	stream["include"] = []string{"reasoning.encrypted_content"}
	stream["tools"] = []map[string]any{{"type": "namespace", "tools": []map[string]string{{"type": "function", "name": "synthetic_tool"}}}}
	streamKey := uuid.NewString()
	payload := requestPreviewKey(t, local.Client(), local.URL, "POST", path, modelToken, streamKey, stream, 200, nil)
	if !strings.Contains(payload, "response.completed") || !strings.Contains(payload, "function_call") {
		t.Fatal("lost SSE terminal or tool event")
	}
	requestPreviewKey(t, local.Client(), local.URL, "POST", path, modelToken, streamKey, stream, 409, nil)
	requestPreview(t, local.Client(), local.URL, "POST", path, modelToken, makeInput("synthetic response", false), 200, nil)
	requestPreview(t, local.Client(), local.URL, "POST", path, modelToken, makeInput("truncate", true), 200, nil)
	if forwarded.Load() != 3 {
		t.Fatalf("forwarded %d requests", forwarded.Load())
	}
	var settled, held, sum, reservation int64
	if err := s.DB.QueryRow(`SELECT COUNT(CASE WHEN state='settled' THEN 1 END),COUNT(CASE WHEN state='reconciliation_required' THEN 1 END),
		COALESCE(SUM(amount),0),COALESCE(SUM(CASE WHEN state='reconciliation_required' THEN reserved ELSE 0 END),0)
		FROM usage_requests WHERE tenant=$1`, tenant).Scan(&settled, &held, &sum, &reservation); err != nil {
		t.Fatal(err)
	}
	if settled != 2 || held != 1 || sum != 288 || reservation != 450 {
		t.Fatalf("settled %d pending %d amount %d reservation %d", settled, held, sum, reservation)
	}
	key := uuid.NewString()
	requestPreviewKey(t, local.Client(), local.URL, "POST", path, modelToken, key, makeInput("uncertified cache charge", false), 200, nil)
	var state string
	var paused bool
	if err := s.DB.QueryRow(`SELECT state,EXISTS(SELECT 1 FROM route_pauses p WHERE p.route=u.route AND p.request=u.id)
		FROM usage_requests u WHERE u.idem=$1`, key).Scan(&state, &paused); err != nil || state != "reconciliation_required" || !paused {
		t.Fatalf("uncertified price attempt state=%s route paused=%t error=%v", state, paused, err)
	}
	requestPreview(t, local.Client(), local.URL, "POST", path, modelToken, makeInput("blocked", false), 503, nil)
	if forwarded.Load() != 4 {
		t.Fatal("paused route reached provider")
	}
}

func setUpUpstreamTenant(t *testing.T, s *Server, credit int64) (tenant, device, modelToken string) {
	t.Helper()
	if err := s.Bootstrap("Upstream tenant", "Upstream admin", protocol.Token(), 0); err != nil {
		t.Fatal(err)
	}
	var member string
	if err := s.DB.QueryRow("SELECT tenant,id FROM members WHERE role='admin'").Scan(&tenant, &member); err != nil {
		t.Fatal(err)
	}
	tx, err := s.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err = ledger.Credit(tx, tenant, "synthetic bank fixture", credit); err != nil {
		t.Fatal(err)
	}
	if err = tx.Commit(); err != nil {
		t.Fatal(err)
	}
	device, modelToken = uuid.NewString(), protocol.Token()
	expiry := time.Now().Add(time.Hour).Unix()
	if _, err := s.DB.Exec(`INSERT INTO devices(id,tenant,member,alias,os,build,arch,agent,token,expires)
		VALUES($1,$2,$3,'fixture','windows','26100.4349','x64',$4,$5,$6)`, device, tenant, member, protocol.Version, protocol.Token(), expiry); err != nil {
		t.Fatal(err)
	}
	if _, err := s.DB.Exec("INSERT INTO model_credentials(token,device,expires) VALUES($1,$2,$3)", protocol.SHA([]byte(modelToken)), device, expiry); err != nil {
		t.Fatal(err)
	}
	return tenant, device, modelToken
}

func TestTLSResponsesCountBeforePaidDispatch(t *testing.T) {
	var counts, calls atomic.Int64
	var s *Server
	var device string
	key := protocol.Token()
	upstream := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q map[string]json.RawMessage
		if json.NewDecoder(r.Body).Decode(&q) != nil || r.Method != "POST" || r.Header.Get("Authorization") != "Bearer "+key ||
			string(q["model"]) != `"synthetic-provider"` || string(q["truncation"]) != `"disabled"` {
			t.Error("invalid provider request")
			http.Error(w, "bad request", 400)
			return
		}
		id := r.Header.Get("X-YUE-Request-ID")
		attempt := r.Header.Get("X-YUE-Provider-Attempt-ID")
		var state, persistedAttempt string
		if err := s.DB.QueryRow("SELECT state,provider_attempt_id FROM usage_requests WHERE id=$1", id).Scan(&state, &persistedAttempt); err != nil {
			t.Error(err)
			http.Error(w, "missing reservation", 500)
			return
		}
		input := string(q["input"])
		if r.URL.Path == "/v1/responses/input_tokens" {
			counts.Add(1)
			if state != "reserved" || attempt != "" || q["store"] != nil || q["stream"] != nil || q["max_output_tokens"] != nil || q["service_tier"] != nil ||
				q["tools"] == nil || q["tool_choice"] == nil || q["instructions"] == nil || q["reasoning"] == nil || q["text"] == nil {
				t.Errorf("counter received unexpected preflight fields or state %q", state)
			}
			w.Header().Set("Content-Type", "application/json")
			switch input {
			case `"too much"`:
				fmt.Fprint(w, `{"object":"response.input_tokens","input_tokens":121}`)
			case `"bad count"`:
				fmt.Fprint(w, `{"object":"response.input_tokens","input_tokens":"36"}`)
			case `"revoke"`:
				if _, err := s.DB.Exec("UPDATE devices SET revoked=1 WHERE id=$1", device); err != nil {
					t.Error(err)
				}
				fmt.Fprint(w, `{"object":"response.input_tokens","input_tokens":36}`)
			default:
				fmt.Fprint(w, `{"object":"response.input_tokens","input_tokens":36}`)
			}
			return
		}
		calls.Add(1)
		if r.URL.Path != "/v1/responses" || state != "dispatched" || attempt == "" || attempt != persistedAttempt ||
			string(q["store"]) != "false" || string(q["service_tier"]) != `"default"` || string(q["max_output_tokens"]) != "15" {
			t.Errorf("paid endpoint received unexpected fields or state %q", state)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		usage := `{"input_tokens":36,"input_tokens_details":{"cached_tokens":10},"output_tokens":8,"output_tokens_details":{"reasoning_tokens":2},"total_tokens":44}`
		output := `[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"fixture received"}]}]`
		switch input {
		case `"start"`:
			item := `{"type":"function_call","id":"fc_fixture","call_id":"call_fixture","name":"fixture_lookup","arguments":"{}","status":"completed"}`
			fmt.Fprintf(w, "event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":0,\"item\":%s}\n\n", item)
			output = "[" + item + "]"
		case `"outside envelope"`:
			usage = `{"input_tokens":121,"input_tokens_details":{"cached_tokens":121},"output_tokens":1,"total_tokens":122}`
		case `"inconsistent terminal"`:
			fmt.Fprint(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"object\":\"response\",\"id\":\"resp_other\",\"model\":\"synthetic-provider\",\"status\":\"completed\"}}\n\n")
		default:
			if !strings.Contains(input, `"type":"function_call_output"`) || !strings.Contains(input, `"call_id":"call_fixture"`) || !strings.Contains(input, "synthetic tool result") {
				t.Error("paid endpoint did not receive the related tool call output")
			}
		}
		fmt.Fprintf(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":{\"object\":\"response\",\"id\":\"resp_fixture\",\"model\":\"synthetic-provider\",\"service_tier\":\"default\",\"status\":\"completed\",\"output\":%s,\"usage\":%s}}\n\n", output, usage)
	}))
	defer upstream.Close()
	s = openTestServer(t, Config{
		Mode: "all", DataDir: t.TempDir(), Model: "synthetic-provider", Upstream: upstream.URL + "/v1/responses",
		UpstreamKey: key, CountUpstreamInput: true, InputLimit: 120, OutputLimit: 15,
		Price: ledger.Price{ID: "provider-certified-fixture", Input: "2.50", Cached: "0.25", Output: "10.00"},
	})
	s.upstreamHTTP = upstream.Client()
	var tenant, token string
	tenant, device, token = setUpUpstreamTenant(t, s, 10)
	local := httptest.NewServer(s.Handler())
	defer local.Close()
	request := func(credential string, input any, status int, expectedText string) string {
		t.Helper()
		idem := uuid.NewString()
		payload := requestPreviewKey(t, local.Client(), local.URL, "POST", "/gateway/v1/responses", credential, idem, map[string]any{
			"model": "synthetic-provider", "input": input, "store": true, "stream": true, "max_output_tokens": 100,
			"instructions": "Call fixture_lookup when asked.", "tool_choice": "auto",
			"tools": []map[string]any{{"type": "function", "name": "fixture_lookup", "parameters": map[string]any{"type": "object"}}},
			"text":  map[string]any{"format": map[string]string{"type": "text"}}, "reasoning": map[string]string{"effort": "low"},
		}, status, nil)
		if expectedText != "" && !strings.Contains(payload, expectedText) {
			t.Fatalf("request %s missing %s: %s", idem, expectedText, payload)
		}
		return idem
	}
	check := func(idem, expectedState string, expectedAmount int64) {
		t.Helper()
		var state string
		var amount int64
		if err := s.DB.QueryRow("SELECT state,COALESCE(amount,0) FROM usage_requests WHERE idem=$1", idem).Scan(&state, &amount); err != nil ||
			state != expectedState || amount != expectedAmount {
			t.Fatalf("request %s state=%s amount=%d err=%v, expected %s %d", idem, state, amount, err, expectedState, expectedAmount)
		}
	}
	request(protocol.Token(), "unauthorized", 401, "INVALID_MODEL_CREDENTIAL")
	request(token, "empty wallet", 402, "WALLET")
	if counts.Load() != 0 || calls.Load() != 0 {
		t.Fatal("failed admission reached provider")
	}
	tx, err := s.DB.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if err := ledger.Credit(tx, tenant, "fund fixture", 10000); err != nil {
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	check(request(token, "too much", 413, "MODEL_INPUT_LIMIT"), "released", 0)
	check(request(token, "bad count", 503, "INPUT_COUNT_UNAVAILABLE"), "released", 0)
	check(request(token, "revoke", 401, "INVALID_MODEL_CREDENTIAL"), "released", 0)
	if counts.Load() != 3 || calls.Load() != 0 {
		t.Fatal("paid endpoint reached during failed preflight")
	}
	if _, err := s.DB.Exec("UPDATE devices SET revoked=0 WHERE id=$1", device); err != nil {
		t.Fatal(err)
	}
	first := request(token, "start", 200, `"call_id":"call_fixture"`)
	check(first, "settled", 148)
	second := request(token, []map[string]string{
		{"type": "message", "role": "user", "content": "start"},
		{"type": "function_call", "call_id": "call_fixture", "name": "fixture_lookup", "arguments": "{}"},
		{"type": "function_call_output", "call_id": "call_fixture", "output": "synthetic tool result"},
	}, 200, "fixture received")
	check(second, "settled", 148)
	var id string
	var actual ledger.Usage
	if err := s.DB.QueryRow("SELECT id,input_tokens,cached_tokens,output_tokens,reasoning_tokens FROM usage_requests WHERE idem=$1", second).
		Scan(&id, &actual.Input, &actual.Cached, &actual.Output, &actual.Reasoning); err != nil || actual != (ledger.Usage{Input: 36, Cached: 10, Output: 8, Reasoning: 2}) {
		t.Fatalf("settled tokens %+v, err=%v", actual, err)
	}
	actual.Output++
	if err := s.Ledger().Finish(context.Background(), id, &actual, false); !errors.Is(err, ledger.ErrUsageConflict) {
		t.Fatalf("conflicting second settlement: %v", err)
	}
	check(second, "settled", 148)
	check(request(token, "inconsistent terminal", 200, "response.completed"), "reconciliation_required", 0)
	check(request(token, "outside envelope", 200, "response.completed"), "settled", 40)
	request(token, "after route pause", 503, "ROUTE_PAUSED")
	if counts.Load() != 7 || calls.Load() != 4 {
		t.Fatalf("counter calls=%d, paid calls=%d", counts.Load(), calls.Load())
	}
}
