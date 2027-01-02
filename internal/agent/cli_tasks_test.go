package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
)

type localDraftFixture struct {
	dir   string
	state string
	ctx   context.Context
}

func localDraftTest(t *testing.T) *localDraftFixture {
	t.Helper()
	root := t.TempDir()
	original := makeAgentHTTPClient
	t.Cleanup(func() { makeAgentHTTPClient = original })
	makeAgentHTTPClient = func() *http.Client {
		return &http.Client{Transport: handlerTransport{http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			t.Error("local task made a network request")
			w.WriteHeader(http.StatusForbidden)
		})}}
	}
	return &localDraftFixture{dir: root, state: filepath.Join(root, "临时工作台"), ctx: t.Context()}
}

func (f *localDraftFixture) call(t *testing.T, exit int, args ...string) cliObject {
	t.Helper()
	var out, stderr bytes.Buffer
	opts := CLIOptions{HomeDir: f.dir, StateDir: f.state, Stdout: &out, Stderr: &stderr}
	got := RunCLI(f.ctx, append(args, "--compact"), opts)
	var result cliObject
	if got != exit || stderr.Len() > 0 || json.Unmarshal(out.Bytes(), &result) != nil || result["ok"] != (exit == 0) || strings.Count(out.String(), "\n") != 1 {
		t.Fatalf("%v exit %d, stdout %s, stderr %s", args, got, &out, &stderr)
	}
	return result
}

func (f *localDraftFixture) receipt(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(f.state, "draft-receipts.json"))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestTaskCatalogAndPreview(t *testing.T) {
	f := localDraftTest(t)
	for _, cmd := range taskCommands() {
		if cmd.AgentSafe {
			t.Error("task must not expand allowlist", cmd.Name)
		}
	}
	for _, args := range [][]string{{"tool", "list"}, {"tool", "ls"}, {"tool", "status"}} {
		if got := f.call(t, 0, args...); got["total"] != float64(3) {
			t.Fatal(got)
		}
	}
	if got := f.call(t, 0, "tool", "list", "客户", "晨会"); got["total"] != float64(1) {
		t.Fatal(got)
	}
	if got := f.call(t, 0, "tool", "schema", "ke-hu-chen-hui"); got["tool"].(cliObject)["network"] != false || got["flags"] == nil {
		t.Fatal(got)
	}
	if got := f.call(t, 0, "tool", "status", "weekly-report"); got["items"].([]any)[0].(cliObject)["status"] != "ready" {
		t.Fatal(got)
	}
	if got := f.call(t, 0, "tool", "prepare", "weekly-report"); got["status"] != "needs_input" {
		t.Fatal(got)
	}
	file := filepath.Join(f.dir, "example with spaces.md")
	for _, args := range [][]string{
		{"tool", "prepare", "weekly-report", "--input", file},
		{"tool", "run", "weekly-report", "--input-file", file, "--dry-run"},
		{"run", "weekly-report", "--input", file, "--dry-run"},
	} {
		got := f.call(t, 0, args...)
		if got["write"] != false || got["network"] != false || got["status"] != "planned" ||
			!reflect.DeepEqual(got["next_args"], []any{"run", "weekly-report", "--draft", "--input", file}) {
			t.Fatal(got)
		}
	}
	if got := f.call(t, 1, "tool", "schema", "custom-instructions"); got["code"] != "TOOL_NOT_FOUND" {
		t.Fatal(got)
	}
	if got := f.call(t, 1, "result"); got["code"] != "TASK_NOT_FOUND" {
		t.Fatal(got)
	}
	if _, err := os.Stat(f.state); !os.IsNotExist(err) {
		t.Fatal("read-only commands created state", err)
	}
}

func TestTaskDraftAndReplay(t *testing.T) {
	f := localDraftTest(t)
	file := filepath.Join(f.dir, "临时输入.csv")
	raw := "\ufeff客户,进展,跟进日期,下一步\r\n示例甲,待确认,2026-12-30,邮件\r\n示例乙,\"多行,\n记录\",2026-12-31,复核\r\n示例丙,记录,错误,补录\r\n示例甲,记录,2027-01-02,汇总\r\n"
	writeTestFile(t, file, []byte(raw))
	args := []string{"run", "ke-hu-chen-hui", "--input", file, "--date", "2026-12-31", "--request-id", "check-1", "--draft"}
	got := f.call(t, 0, args...)
	txt := fieldText(got, "draft")
	if got["status"] != "completed" || got["replayed"] != false || got["request_id"] != "check-1" || !strings.Contains(txt, "多条记录") ||
		strings.Index(txt, "示例乙") > strings.Index(txt, "示例甲") || !strings.Contains(txt, "A 第 3 行") || !strings.Contains(txt, "A 第 5 行") || !strings.Contains(txt, "A 第 6 行") {
		t.Fatal(got)
	}
	for _, k := range []string{"overdue", "today", "unverified", "later"} {
		if got["counts"].(cliObject)[k] != float64(1) {
			t.Fatal(got)
		}
	}
	before := f.receipt(t)
	for _, secret := range []string{"示例甲", "示例乙", "临时输入", "多行", "邮件", "复核", f.dir} {
		if strings.Contains(before, secret) {
			t.Error("receipt includes source data")
		}
	}
	if st, err := os.Stat(filepath.Join(f.state, "draft-receipts.json")); err != nil || runtime.GOOS != "windows" && st.Mode().Perm()&0077 != 0 {
		t.Fatal(st, err)
	}
	summary := f.call(t, 0, "result")
	if summary["request_id"] != "check-1" || summary["draft"] != nil || !reflect.DeepEqual(summary["counts"], got["counts"]) {
		t.Fatal(summary)
	}
	for _, q := range [][]string{args, {"resume", "--input", file}, {"result", "check-1", "--input", file}, {"result", "--request-id", "check-1", "--input", file}} {
		if r := f.call(t, 0, q...); r["draft"] != txt || r["replayed"] != true {
			t.Fatal(r)
		}
	}
	changed := slices.Clone(args)
	changed[5] = "2027-01-02"
	if r := f.call(t, 3, changed...); r["code"] != "TASK_REQUEST_CONFLICT" {
		t.Fatal(r)
	}
	if r := f.call(t, 3, "run", "weekly-report", "--input", file, "--request-id", "check-1"); r["code"] != "TASK_REQUEST_CONFLICT" {
		t.Fatal(r)
	}
	writeTestFile(t, file, []byte(raw+"\n"))
	if r := f.call(t, 3, args...); r["code"] != "TASK_REQUEST_CONFLICT" {
		t.Fatal(r)
	}
	if f.receipt(t) != before {
		t.Fatal("replay or conflict mutated a completed record")
	}
}

func TestTaskResumeValidationAndInterruption(t *testing.T) {
	f := localDraftTest(t)
	file := filepath.Join(f.dir, "input.csv")
	writeTestFile(t, file, []byte("客户,客户\n示例,示例\n"))
	args := []string{"tool", "run", "ke-hu-chen-hui", "--input", file, "--request-id", "example"}
	r := f.call(t, 1, args...)
	if r["status"] != "failed" || r["code"] != "TASK_FORMAT_INVALID" || r["request_id"] != "example" || strings.Contains(f.receipt(t), "示例") {
		t.Fatal(r)
	}
	if q := f.call(t, 0, "result", "example"); q["failure_code"] != "TASK_FORMAT_INVALID" || q["status"] != "failed" {
		t.Fatal(q)
	}
	if q := f.call(t, 3, args...); q["code"] != "TASK_RESUME_REQUIRED" {
		t.Fatal(q)
	}
	payload := []byte("customer,due_date\nExample,2026-11-11\n")
	writeTestFile(t, file, payload)
	cancelled, cancel := context.WithCancel(t.Context())
	cancel()
	f.ctx = cancelled
	if q := f.call(t, 1, "resume", "example", "--input", file); q["code"] != "TASK_INTERRUPTED" {
		t.Fatal(q)
	}
	f.ctx = t.Context()
	writeTestFile(t, file, append(payload, '\n'))
	if q := f.call(t, 3, "resume", "example", "--input", file); q["code"] != "TASK_REQUEST_CONFLICT" {
		t.Fatal(q)
	}
	writeTestFile(t, file, payload)
	if q := f.call(t, 0, "resume", "example", "--input", file); q["status"] != "completed" || q["replayed"] != false {
		t.Fatal(q)
	}
}

func TestTaskWeeklyReportInputBounds(t *testing.T) {
	f := localDraftTest(t)
	file := filepath.Join(f.dir, "notes.md")
	writeTestFile(t, file, []byte("已完成：核对样例\n\n进行中:复测\n下周计划:发布\n风险:待核实\n未验证\n\x1b[31m![alt](file://example)\n"))
	r := f.call(t, 0, "run", "weekly-report", "--input", file)
	if !strings.Contains(fieldText(r, "draft"), "A 第 6 行") || strings.Contains(fieldText(r, "draft"), "\x1b") || strings.Contains(fieldText(r, "draft"), "![alt]") || r["counts"].(cliObject)["unverified"] != float64(2) {
		t.Fatal(r)
	}
	for _, data := range [][]byte{{}, {0xff}, {'a', 0}, bytes.Repeat([]byte("a"), maxTaskBytes+1)} {
		writeTestFile(t, file, data)
		if q := f.call(t, 1, "run", "weekly-report", "--input", file); q["code"] != "TASK_INPUT_INVALID" {
			t.Fatal(q)
		}
	}
	if q := f.call(t, 1, "run", "weekly-report", "--request-id", "../tmp", "--input", file); q["code"] != "TASK_ID_INVALID" {
		t.Fatal(q)
	}
	if q := f.call(t, 1, "run", "weekly-report", "--date", "2026-02-29", "--input", file); q["code"] != "TASK_DATE_INVALID" {
		t.Fatal(q)
	}
	link := filepath.Join(f.dir, "linked.md")
	writeTestFile(t, file, []byte("example"))
	if os.Symlink(file, link) == nil {
		if q := f.call(t, 1, "run", "weekly-report", "--input", link); q["code"] != "TASK_INPUT_INVALID" {
			t.Fatal(q)
		}
	}
}

func TestTaskReconciliation(t *testing.T) {
	f := localDraftTest(t)
	a, b := filepath.Join(f.dir, "A.csv"), filepath.Join(f.dir, "B.csv")
	writeTestFile(t, a, []byte("编号,金额\nA,0.30\nB,5\nC,1\nC,2\nD,3\nF,12.111\n"))
	writeTestFile(t, b, []byte("id,amount\nC,3\nA,0.20\nE,4\nD,3.00\nF,12\n"))
	got := f.call(t, 0, "tool", "run", "sheet-reconcile", "--input", a, "--against", b)
	for k, want := range map[string]int{"matched": 1, "missing": 2, "duplicate": 1, "invalid": 1, "different": 1, "keys": 6, "rows": 11} {
		if got["counts"].(cliObject)[k] != float64(want) {
			t.Fatal(k, got)
		}
	}
	txt := fieldText(got, "draft")
	if !strings.Contains(txt, "0.30 − 0.20 = 0.10") || !strings.Contains(txt, "A 第 2 行、B 第 3 行") {
		t.Fatal(txt)
	}
	if q := f.call(t, 3, "result", "--input", a); q["code"] != "TASK_REQUEST_CONFLICT" {
		t.Fatal(q)
	}
	writeTestFile(t, a, []byte("编号,应收,实收\nA,-0.20,0.01\nB,1.0,1.00\n"))
	got = f.call(t, 0, "run", "sheet-reconcile", "--input", a)
	if !strings.Contains(fieldText(got, "draft"), "-0.20 − 0.01 = -0.21") || got["counts"].(cliObject)["matched"] != float64(1) {
		t.Fatal(got)
	}
}
