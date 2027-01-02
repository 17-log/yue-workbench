package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

const taskSheetSample = `{"ok":true,"outcome":"success","identity":"user","data":{"complete":true,"hasMore":false,"truncationReasons":[],"resolvedRange":"B6:C8","returnedRange":"B6:C8","colIndices":["B","C"],"rowIndices":[6,7,8],"cells":[[{"value":"客户"},{"value":"跟进日期"}],[{},{}],[{"value":"ExampleLine"},{"value":"2026-11-01"}]]}}`

// A subprocess stand-in exercises stdout/stderr handling on all platforms,
// without looking up dws or opening a user account.
func TestTaskSheetHelper(t *testing.T) {
	mode := os.Getenv("YUE_TEST_SHEET_HELPER")
	if mode == "" {
		return
	}
	fmt.Fprint(os.Stderr, "sensitive-diagnostic")
	if mode == "failed" {
		fmt.Print("sensitive-body")
		os.Exit(1)
	}
	fmt.Print(taskSheetSample)
	os.Exit(0)
}

func TestTaskDingSheetExplicitRead(t *testing.T) {
	f := localDraftTest(t)
	original := makeSheetCommand
	t.Cleanup(func() { makeSheetCommand = original })
	calls := 0
	mode := "failed"
	makeSheetCommand = func(ctx context.Context, name string, args ...string) (*exec.Cmd, error) {
		calls++
		if name != "dws" || !slices.Equal(args, []string{"sheet", "+read", "--node", "Doc_1", "--sheet-id", "Sheet-2", "--range", "B6:C8", "--value-render-option", "formatted_value", "--format", "json"}) {
			t.Fatalf("unexpected command %s %q", name, args)
		}
		cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestTaskSheetHelper$")
		cmd.Env = append(os.Environ(), "YUE_TEST_SHEET_HELPER="+mode)
		return cmd, nil
	}
	source := []string{"--dingtalk-sheet", "Doc_1", "--sheet-id", "Sheet-2", "--range", "b6:c8"}
	query := append([]string{"run", "ke-hu-chen-hui", "--request-id", "test-read", "--date", "2026-11-02"}, source...)
	for _, args := range [][]string{append(slices.Clone(query), "--dry-run"), append([]string{"tool", "prepare", "ke-hu-chen-hui"}, source...)} {
		r := f.call(t, 0, args...)
		if r["network"] != false || r["execution_network"] != true || r["write"] != false || strings.Contains(fmt.Sprint(r), "Doc_1") {
			t.Fatal(r)
		}
	}
	if _, err := os.Stat(f.state); !os.IsNotExist(err) || calls != 0 {
		t.Fatal("preview ran a command or created state")
	}
	for _, args := range [][]string{
		{"run", "ke-hu-chen-hui", "--dingtalk-sheet", "Doc_1"},
		{"run", "ke-hu-chen-hui", "--sheet-id", "Sheet-2", "--range", "B6:C8"},
		append(slices.Clone(query), "--input", "local.csv"),
		append([]string{"run", "weekly-report"}, source...),
		append(slices.Clone(query), "--sheet-id", "--bad"),
		append(slices.Clone(query), "--dingtalk-sheet", "abc&other"),
		append(slices.Clone(query), "--range", "A1:Z5000"),
		append(slices.Clone(query), "--range", "B1:A20"),
		append(slices.Clone(query), "--range", "B1:C"),
	} {
		f.call(t, 1, args...)
	}
	if calls != 0 {
		t.Fatal("invalid arguments reached dws")
	}
	failed := f.call(t, 1, query...)
	if failed["code"] != "TASK_DWS_FAILED" || strings.Contains(fmt.Sprint(failed), "sensitive") || calls != 1 {
		t.Fatal(failed, calls)
	}
	mode = "success"
	if r := f.call(t, 1, "resume", "test-read"); r["code"] != "TASK_SHEET_REQUIRED" || calls != 1 {
		t.Fatal(r, calls)
	}
	read := append([]string{"resume", "test-read"}, source...)
	r := f.call(t, 0, read...)
	if calls != 2 || r["source"] != "dingtalk_sheet" || r["counts"].(cliObject)["overdue"] != float64(1) || !strings.Contains(fieldText(r, "draft"), "ExampleLine") || !strings.Contains(fieldText(r, "draft"), "A 第 8 行") {
		t.Fatal(r, calls)
	}
	if r := f.call(t, 0, "result"); r["status"] != "completed" || r["draft"] != nil || calls != 2 {
		t.Fatal(r)
	}
	if r := f.call(t, 3, append(slices.Clone(read), "--range", "A1:C3")...); r["code"] != "TASK_REQUEST_CONFLICT" || calls != 2 {
		t.Fatal(r)
	}
	if r := f.call(t, 0, query...); r["replayed"] != true || calls != 3 {
		t.Fatal(r)
	}
	hist := f.receipt(t)
	for _, v := range []string{"ExampleLine", "Sheet-2", "Doc_1", "B6:C8", "sensitive"} {
		if strings.Contains(hist, v) {
			t.Fatal("receipt contains source data")
		}
	}
}

func TestTaskSheetRejectsAmbiguousResults(t *testing.T) {
	s, err := (taskFlags{dingNode: "Doc", dingID: "Sheet", dingRange: "B6:C8"}).dingSource()
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range [][2]string{
		{`"ok":true`, `"ok":false`}, {`"outcome":"success"`, `"outcome":"pending"`},
		{`"identity":"user"`, `"identity":"app"`}, {`"complete":true`, `"complete":false`},
		{`"hasMore":false`, `"hasMore":true`}, {`"hasMore":false,`, ``},
		{`"truncationReasons":[]`, `"truncationReasons":["max_cells"]`}, {`"truncationReasons":[],`, ``},
		{`"returnedRange":"B6:C8"`, `"returnedRange":"B6:C7"`}, {`["B","C"]`, `["A","B"]`},
		{`[6,7,8]`, `[6,7,9]`}, {`[{},{}]`, `[{}]`}, {`"ExampleLine"`, `{"rich":"text"}`},
	} {
		raw := strings.Replace(taskSheetSample, r[0], r[1], 1)
		if !json.Valid([]byte(raw)) || raw == taskSheetSample {
			t.Fatal("invalid fixture", r)
		}
		if _, _, err := s.decode([]byte(raw)); err == nil {
			t.Fatal("unexpected acceptance", r)
		}
	}
	var b sheetBuffer
	if _, err := b.Write(make([]byte, (4<<20)+1)); err == nil || b.data.Len() != 0 {
		t.Fatal("unbounded child output")
	}
}
