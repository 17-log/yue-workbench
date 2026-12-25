package agent

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"os"
	"strings"

	"github.com/17-log/yue-workbench/protocol"
)

var errSampleProtocol = errors.New("SAMPLE_PROTOCOL_INVALID")
var errSampleModel = errors.New("SAMPLE_MODEL_FAILED")
var errSampleTool = errors.New("SAMPLE_TOOL_FAILED")
var errSampleToolMissing = errors.New("SAMPLE_TOOL_UNVERIFIED")
var errSampleTimeout = errors.New("SAMPLE_TIMEOUT")
var errSampleOutput = errors.New("SAMPLE_OUTPUT_INVALID")

type sampleExecution struct {
	started, turned, completed bool
	readID, writeID            string
	readComplete               bool
	outputDigest               string
}

type sampleEvent struct {
	Type     string
	ThreadID string `json:"thread_id"`
	Usage    *struct {
		Input  *int64 `json:"input_tokens"`
		Output *int64 `json:"output_tokens"`
	}
	Message string
	Error   *struct{ Message string }
	Item    struct {
		ID, Type, Server, Tool, Status string
		Error                          *struct{ Message string }
		Result                         *struct {
			Value *struct {
				Content string
				Path    string
				Digest  string `json:"sha256"`
			} `json:"structured_content"`
		}
	}
}

// Codex emits a single thread and turn for the pinned synthetic prompt.
// Drain stdout on rejection so the host can complete or reach its deadline.
func (f sampleFixture) parseExecution(reader io.Reader) (sampleExecution, error) {
	var result sampleExecution
	defer func() { _, _ = io.Copy(io.Discard, reader) }()
	lines := bufio.NewScanner(reader)
	lines.Buffer(make([]byte, 32<<10), 1<<20)
	for lines.Scan() {
		var event sampleEvent
		if json.Unmarshal(lines.Bytes(), &event) != nil || event.Type == "" || result.completed {
			return result, errSampleProtocol
		}
		switch event.Type {
		case "thread.started":
			if result.started || event.ThreadID == "" {
				return result, errSampleProtocol
			}
			result.started = true
		case "turn.started":
			if !result.started || result.turned {
				return result, errSampleProtocol
			}
			result.turned = true
		case "item.started", "item.completed":
			item := event.Item
			if item.Type == "mcp_tool_call" && item.Server == "yue_fixture" {
				if err := result.observeTool(event, f); err != nil {
					return result, err
				}
			}
		case "turn.completed":
			u := event.Usage
			if !result.turned || u == nil || u.Input == nil || u.Output == nil || *u.Input < 0 || *u.Output < 0 {
				return result, errSampleProtocol
			}
			result.completed = true
		case "error", "turn.failed":
			message := event.Message
			if event.Error != nil {
				message = event.Error.Message
			}
			return result, sampleHostFailure(message)
		}
	}
	if lines.Err() != nil || !result.completed {
		return result, errSampleProtocol
	}
	if !result.readComplete || result.outputDigest == "" {
		return result, errSampleToolMissing
	}
	return result, nil
}

func (r *sampleExecution) observeTool(event sampleEvent, fixture sampleFixture) error {
	item := event.Item
	if !r.turned || item.ID == "" || len(item.ID) > 200 {
		return errSampleProtocol
	}
	var callID *string
	switch item.Tool {
	case fixture.Read:
		if r.readComplete || r.writeID != "" {
			return errSampleProtocol
		}
		callID = &r.readID
	case fixture.Write:
		if !r.readComplete || r.outputDigest != "" || item.ID == r.readID {
			return errSampleProtocol
		}
		callID = &r.writeID
	default:
		return errSampleProtocol
	}
	if event.Type == "item.started" {
		if *callID != "" || item.Status != "in_progress" {
			return errSampleProtocol
		}
		*callID = item.ID
		return nil
	}
	if *callID != item.ID {
		return errSampleProtocol
	}
	if item.Status == "failed" || item.Error != nil {
		return errSampleTool
	}
	if item.Status != "completed" || item.Result == nil || item.Result.Value == nil {
		return errSampleProtocol
	}
	proof := item.Result.Value
	if item.Tool == fixture.Read {
		if proof.Content != fixture.Contents {
			return errSampleTool
		}
		r.readComplete = true
	} else {
		if proof.Path != fixture.Output || !protocol.IsSHA256(proof.Digest) {
			return errSampleTool
		}
		r.outputDigest = proof.Digest
	}
	return nil
}

func sampleHostFailure(message string) error {
	// The pinned CLI emits these error prefixes in exec_events JSONL. Do
	// not log the accompanying messages, which may include response data.
	switch {
	case strings.HasPrefix(message, "stream disconnected before completion"),
		strings.Contains(message, "UPSTREAM_PROTOCOL_ERROR:"),
		strings.Contains(message, "UPSTREAM_RESPONSE_MISMATCH:"):
		return errSampleProtocol
	case strings.HasPrefix(message, "request timed out"):
		return errSampleTimeout
	default:
		return errSampleModel
	}
}

func (f sampleFixture) checkOutput(dir, digest string) error {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return errSampleOutput
	}
	defer root.Close()
	info, err := root.Lstat(f.Output)
	if err != nil || !info.Mode().IsRegular() || info.Size() < 1 || info.Size() > 8192 {
		return errSampleOutput
	}
	file, err := root.Open(f.Output)
	if err != nil {
		return errSampleOutput
	}
	defer file.Close()
	opened, err := file.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return errSampleOutput
	}
	data, err := io.ReadAll(io.LimitReader(file, 8193))
	if err != nil || len(data) > 8192 || protocol.SHA(data) != digest {
		return errSampleOutput
	}
	body := string(data)
	for _, required := range f.Required {
		if !strings.Contains(body, required) {
			return errSampleOutput
		}
	}
	return nil
}
