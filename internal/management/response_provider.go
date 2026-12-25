package management

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/17-log/yue-workbench/internal/ledger"
)

// configureInputCounter keeps the tokenizer on the same provider and path.
func configureInputCounter(cfg Config) (string, error) {
	if !cfg.CountUpstreamInput {
		return "", nil
	}
	u, err := url.Parse(cfg.Upstream)
	if err != nil || cfg.Demo || cfg.InputLimit < 1 || u.Scheme != "https" || u.Hostname() == "" || u.User != nil ||
		u.Fragment != "" || !strings.HasSuffix(strings.TrimRight(u.Path, "/"), "/responses") {
		return "", errors.New("input counting requires a certified HTTPS Responses endpoint and positive input limit")
	}
	return u.JoinPath("input_tokens").String(), nil
}

func counterBody(fields map[string]json.RawMessage) ([]byte, bool) {
	counted := map[string]json.RawMessage{}
	for k, v := range fields {
		switch k {
		case "model", "input", "instructions", "parallel_tool_calls", "personality", "reasoning", "text", "tool_choice", "tools", "truncation":
			counted[k] = v
		case "stream", "stream_options", "store", "include", "max_output_tokens", "prompt_cache_key", "prompt_cache_retention", "safety_identifier", "metadata", "service_tier",
			"background", "conversation", "previous_response_id", "audio", "modalities":
			// Transport and output controls do not enter the count. Stateful
			// fields have already been rejected unless empty/off.
		default:
			return nil, false
		}
	}
	raw, err := json.Marshal(counted)
	return raw, err == nil
}

func (s *Server) countInput(ctx context.Context, route modelRoute, raw []byte, request string) (int64, error) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, route.Counter, bytes.NewReader(raw))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+route.Key)
	req.Header.Set("X-YUE-Request-ID", request)
	resp, err := s.httpClientForChannel(nil).Do(req)
	if err != nil {
		return 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return 0, errors.New("input count unavailable")
	}
	const capBytes = 16 << 10
	body, err := io.ReadAll(io.LimitReader(resp.Body, capBytes+1))
	if err != nil || len(body) > capBytes {
		return 0, errors.New("invalid input count response")
	}
	var count struct {
		Object string `json:"object"`
		Tokens *int64 `json:"input_tokens"`
	}
	if json.Unmarshal(body, &count) != nil || count.Object != "response.input_tokens" || count.Tokens == nil || *count.Tokens < 0 {
		return 0, errors.New("invalid input token count")
	}
	return *count.Tokens, nil
}

type responseUsage struct {
	Input   *int64 `json:"input_tokens"`
	Output  *int64 `json:"output_tokens"`
	Total   *int64 `json:"total_tokens"`
	Details *struct {
		Cached            *int64 `json:"cached_tokens"`
		CacheWrite        *int64 `json:"cache_write_tokens"`
		CacheWriteDetails *struct {
			Short int64 `json:"ttl_30m_tokens"`
			Long  int64 `json:"ttl_12h_tokens"`
		} `json:"cache_write_tokens_details"`
	} `json:"input_tokens_details"`
	OutputDetails *struct {
		Reasoning *int64 `json:"reasoning_tokens"`
		Audio     *int64 `json:"audio_tokens"`
	} `json:"output_tokens_details"`
}

func (v *responseUsage) extraCharges() bool {
	if v == nil {
		return false
	}
	in, out := v.Details, v.OutputDetails
	return (in != nil && ((in.CacheWrite != nil && *in.CacheWrite != 0) ||
		(in.CacheWriteDetails != nil && (in.CacheWriteDetails.Short != 0 || in.CacheWriteDetails.Long != 0)))) ||
		(out != nil && out.Audio != nil && *out.Audio != 0)
}

func (v *responseUsage) normalized() *ledger.Usage {
	if v == nil || v.Input == nil || v.Output == nil || v.Details == nil || v.Details.Cached == nil || v.Total == nil || v.extraCharges() {
		return nil
	}
	u := &ledger.Usage{Input: *v.Input, Output: *v.Output, Cached: *v.Details.Cached}
	if v.OutputDetails != nil {
		if v.OutputDetails.Reasoning != nil {
			u.Reasoning = *v.OutputDetails.Reasoning
		}
	}
	if !u.Valid() || u.Input > math.MaxInt64-u.Output || *v.Total != u.Input+u.Output {
		return nil
	}
	return u
}

// normalizedRelaxed parses Responses usage from dynamic BYOK proxies (e.g. sub2api,
// New API, LiteLLM) where optional details or total_tokens may be omitted, and preserves
// cache_write_tokens into ledger.Usage.CacheCreation without pausing the route.
func (v *responseUsage) normalizedRelaxed() *ledger.Usage {
	if v == nil || v.Input == nil || v.Output == nil {
		return nil
	}
	var cached, cacheCreate, reasoning int64
	if v.Details != nil {
		if v.Details.Cached != nil && *v.Details.Cached > 0 {
			cached = *v.Details.Cached
		}
		if v.Details.CacheWrite != nil && *v.Details.CacheWrite > 0 {
			cacheCreate = *v.Details.CacheWrite
		} else if v.Details.CacheWriteDetails != nil {
			cw := v.Details.CacheWriteDetails.Short + v.Details.CacheWriteDetails.Long
			if cw > 0 {
				cacheCreate = cw
			}
		}
	}
	if v.OutputDetails != nil && v.OutputDetails.Reasoning != nil && *v.OutputDetails.Reasoning > 0 {
		reasoning = *v.OutputDetails.Reasoning
	}
	input := *v.Input
	if cached > input {
		cached = input
	}
	if cacheCreate > input-cached {
		// Some proxies report cache_write_tokens additively outside input_tokens.
		if input <= math.MaxInt64-cacheCreate {
			input += cacheCreate
		} else {
			cacheCreate = input - cached
		}
	}
	u := &ledger.Usage{Input: input, Output: *v.Output, Cached: cached, CacheCreation: cacheCreate, Reasoning: reasoning}
	if !u.Valid() || u.Input > math.MaxInt64-u.Output {
		return nil
	}
	return u
}

type providerResponse struct {
	ID          string         `json:"id"`
	Object      string         `json:"object"`
	Model       string         `json:"model"`
	Status      string         `json:"status"`
	Usage       *responseUsage `json:"usage"`
	ServiceTier string         `json:"service_tier"`
}

func (r providerResponse) matches(model string) bool {
	return r.Object == "response" && r.ID != "" && len(r.ID) <= 200 && r.Model == model
}

func (r providerResponse) wrongRoute(model string) bool {
	return (r.Model != "" && r.Model != model) || (r.ServiceTier != "" && r.ServiceTier != "default")
}

func terminalResponse(status string) bool {
	switch status {
	case "completed", "incomplete", "failed", "cancelled":
		return true
	}
	return false
}

type streamUsage struct {
	model, responseID, finalStatus string
	usage                          *ledger.Usage
	invalid                        bool
	pause                          bool
}

func usageEventLabel(label string) bool {
	return label == "response.created" || (strings.HasPrefix(label, "response.") && terminalResponse(strings.TrimPrefix(label, "response.")))
}

func (s *streamUsage) observe(label string, data []byte) {
	var event struct {
		Type     string           `json:"type"`
		Response providerResponse `json:"response"`
	}
	if json.Unmarshal(data, &event) != nil {
		if usageEventLabel(label) {
			s.invalid = true
		}
		return
	}
	if !usageEventLabel(event.Type) && !usageEventLabel(label) {
		return
	}
	r := event.Response
	if r.wrongRoute(s.model) {
		s.invalid, s.pause = true, true
		return
	}
	if (label != "" && label != event.Type) || !r.matches(s.model) || (s.responseID != "" && r.ID != s.responseID) {
		s.invalid = true
		return
	}
	s.responseID = r.ID
	if event.Type == "response.created" {
		return
	}
	status := strings.TrimPrefix(event.Type, "response.")
	if r.Status == status && r.Usage.extraCharges() {
		s.invalid, s.pause = true, true
		return
	}
	usage := r.Usage.normalized()
	if r.Status != status || usage == nil ||
		(s.finalStatus != "" && (s.finalStatus != status || *s.usage != *usage)) {
		s.invalid = true
		return
	}
	s.finalStatus, s.usage = status, usage
}

func copySSE(w http.ResponseWriter, body io.Reader, model string) (*ledger.Usage, bool) {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 32<<10), 8<<20)
	flush, _ := w.(http.Flusher)
	observation := streamUsage{model: model}
	var data bytes.Buffer
	label := ""
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			if data.Len() > 0 || label != "" {
				observation.observe(label, data.Bytes())
			}
			data.Reset()
			label = ""
		} else if value, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			if data.Len()+len(value) > 8<<20 {
				return nil, observation.pause
			}
			if data.Len() > 0 {
				data.WriteByte('\n')
			}
			data.Write(bytes.TrimPrefix(value, []byte(" ")))
		} else if value, ok := bytes.CutPrefix(line, []byte("event:")); ok {
			label = string(bytes.TrimPrefix(value, []byte(" ")))
		}
		if _, err := w.Write(line); err != nil {
			break
		}
		if _, err := w.Write([]byte("\n")); err != nil {
			break
		}
		if flush != nil {
			flush.Flush()
		}
	}
	if observation.invalid {
		return nil, observation.pause
	}
	return observation.usage, false
}

// copySSERelaxed forwards Responses SSE events verbatim for dynamic BYOK upstreams
// (such as sub2api or New API) and extracts terminal token usage for billing.
func copySSERelaxed(w http.ResponseWriter, body io.Reader) *ledger.Usage {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 32<<10), 8<<20)
	flush, _ := w.(http.Flusher)
	var data bytes.Buffer
	var usage *ledger.Usage
	observe := func(raw []byte) {
		var ev struct {
			Type     string           `json:"type"`
			Response providerResponse `json:"response"`
		}
		if json.Unmarshal(raw, &ev) != nil {
			return
		}
		if terminalResponse(ev.Response.Status) || strings.HasPrefix(ev.Type, "response.completed") || strings.HasPrefix(ev.Type, "response.incomplete") {
			if u := ev.Response.Usage.normalizedRelaxed(); u != nil {
				usage = u
			}
		}
	}
	for scanner.Scan() {
		line := scanner.Bytes()
		if len(line) == 0 {
			if data.Len() > 0 {
				observe(data.Bytes())
				data.Reset()
			}
		} else if value, ok := bytes.CutPrefix(line, []byte("data:")); ok {
			if data.Len()+len(value) <= 8<<20 {
				if data.Len() > 0 {
					data.WriteByte('\n')
				}
				data.Write(bytes.TrimPrefix(value, []byte(" ")))
			}
		}
		if _, err := w.Write(line); err != nil {
			break
		}
		if _, err := w.Write([]byte("\n")); err != nil {
			break
		}
		if flush != nil {
			flush.Flush()
		}
	}
	if data.Len() > 0 {
		observe(data.Bytes())
	}
	return usage
}
