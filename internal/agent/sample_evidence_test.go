package agent

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/17-log/yue-workbench/protocol"
)

const sampleMarkdown = "# 会议结论\n陈晨负责核对设备。\n## 行动项\n11月30日提交清单。\n"

func TestSampleExecutionRequiresMatchingReadAndWrite(t *testing.T) {
	digest := protocol.SHA([]byte(sampleMarkdown))
	call := func(kind, id, tool, status string, result map[string]string) string {
		item := map[string]any{"id": id, "type": "mcp_tool_call", "server": "yue_fixture", "tool": tool, "status": status}
		if result != nil {
			item["result"] = map[string]any{"structured_content": result}
		}
		data, err := json.Marshal(map[string]any{"type": kind, "item": item})
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	start := []string{`{"type":"thread.started","thread_id":"fixture-thread"}`, `{"type":"turn.started"}`}
	readStarted := call("item.started", "read-1", "read_notes", "in_progress", nil)
	readFinished := call("item.completed", "read-1", "read_notes", "completed", map[string]string{"content": fixtureContents})
	writeStarted := call("item.started", "write-1", "write_notes", "in_progress", nil)
	writeFinished := call("item.completed", "write-1", "write_notes", "completed", map[string]string{"path": fixtureOutput, "sha256": digest})
	finished := `{"type":"turn.completed","usage":{"input_tokens":15,"output_tokens":5}}`
	tools := []string{readStarted, readFinished, writeStarted, writeFinished}
	for _, tc := range []struct {
		name   string
		events []string
		want   error
	}{
		{"complete", append(slices.Clone(tools), finished), nil},
		{"text only", []string{`{"type":"item.completed","item":{"type":"agent_message","id":"text","text":"success"}}`, finished}, errSampleToolMissing},
		{"file write without approved tool", []string{`{"type":"item.completed","item":{"type":"file_change","id":"fake-write","status":"completed"}}`, finished}, errSampleToolMissing},
		{"missing completion", tools, errSampleProtocol},
		{"mismatched item ID", []string{readStarted, strings.ReplaceAll(readFinished, "read-1", "wrong-1")}, errSampleProtocol},
		{"write before read", []string{writeStarted}, errSampleProtocol},
		{"failed write", []string{readStarted, readFinished, writeStarted, call("item.completed", "write-1", "write_notes", "failed", nil)}, errSampleTool},
		{"upstream lost stream", []string{`{"type":"turn.failed","error":{"message":"stream disconnected before completion: missing event"}}`}, errSampleProtocol},
		{"gateway protocol error", []string{`{"type":"error","message":"unexpected status 502 Bad Gateway: UPSTREAM_PROTOCOL_ERROR: invalid model stream"}`}, errSampleProtocol},
		{"model timed out", []string{`{"type":"turn.failed","error":{"message":"request timed out"}}`}, errSampleTimeout},
		{"continuation failed", []string{readStarted, readFinished, `{"type":"turn.failed","error":{"message":"upstream failed"}}`}, errSampleModel},
		{"spurious terminal", append(slices.Clone(tools), finished, finished), errSampleProtocol},
		{"malformed JSONL", []string{`{"type`}, errSampleProtocol},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stream := strings.Join(append(slices.Clone(start), tc.events...), "\n") + "\n"
			actual, err := meetingFixture.parseExecution(strings.NewReader(stream))
			if !errors.Is(err, tc.want) || !actual.started {
				t.Fatalf("evidence = %+v, error = %v, wanted %v", actual, err, tc.want)
			}
			if tc.want == nil && actual.outputDigest != digest {
				t.Fatalf("expected successful write digest, received %+v", actual)
			}
		})
	}
}

func TestSampleOutputRequiresWrittenDigestAndExpectedFields(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, fixtureOutput)
	contents := []byte(sampleMarkdown)
	digest := protocol.SHA(contents)
	if err := os.WriteFile(path, contents, 0600); err != nil {
		t.Fatal(err)
	}
	if err := meetingFixture.checkOutput(dir, digest); err != nil {
		t.Fatal(err)
	}
	edited := append(slices.Clone(contents), []byte("rewritten")...)
	if err := os.WriteFile(path, edited, 0600); err != nil {
		t.Fatal(err)
	}
	if err := meetingFixture.checkOutput(dir, digest); !errors.Is(err, errSampleOutput) {
		t.Fatalf("local modification accepted: %v", err)
	}
	incomplete := []byte("会议结论\n行动项\n陈晨")
	if err := os.WriteFile(path, incomplete, 0600); err != nil {
		t.Fatal(err)
	}
	if err := meetingFixture.checkOutput(dir, protocol.SHA(incomplete)); !errors.Is(err, errSampleOutput) {
		t.Fatalf("missing content accepted: %v", err)
	}
}
