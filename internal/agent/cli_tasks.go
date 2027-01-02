package agent

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

// Only these compiled handlers are executable. Installed skills, remote metadata
// and office connectors cannot register commands or change the execution target.
type draftTool struct {
	slug, name, summary, input, example string
	render                              func([]byte, []byte, string) (localDraft, error)
}

type localDraft struct {
	text   string
	counts map[string]int
}

var draftTools = []draftTool{
	{"ke-hu-chen-hui", "客户晨会", "按日期整理跟进、逾期和待核实项", "UTF-8 CSV，客户、跟进日期、进展、下一步、负责人、风险。至少含客户列及一列跟进信息。也可显式选择钉钉工作表。",
		"yue run ke-hu-chen-hui --input followups.csv --draft", morningDraft},
	{"weekly-report", "周报汇总", "按明确标签整理本周成果、进展、风险和计划", "UTF-8 文本或 Markdown，每行一项，可用已完成、进行中、风险、下周计划等前缀。",
		"yue run weekly-report --input notes.md --draft", weeklyDraft},
	{"sheet-reconcile", "表格对账", "按编号核对两列金额或两张表，列出差异、缺失和重复项", "UTF-8 CSV，编号、应收、实收。也可用 --against 指定第二份 CSV，两份各含编号和金额。",
		"yue run sheet-reconcile --input expected.csv --against actual.csv --draft", reconcileDraft},
}

func (t draftTool) info() cliObject {
	info := cliObject{"slug": t.slug, "name": t.name, "summary": t.summary, "source": "builtin", "input": t.input, "network": false, "write": true, "writes": "local_receipt", "external_write": false}
	if t.slug == "ke-hu-chen-hui" {
		info["optional_source"] = cliObject{"name": "dingtalk_sheet", "network": true, "read_only": true, "requires": "dws sheet +read", "args": sheetSelectorHint}
	}
	return info
}

func taskCatalog(query string) []cliObject {
	rows := []cliObject{}
	for _, t := range draftTools {
		text := strings.ToLower(strings.Join([]string{t.slug, t.name, t.summary, t.input}, " "))
		if !slices.ContainsFunc(strings.Fields(strings.ToLower(query)), func(s string) bool { return !strings.Contains(text, s) }) {
			rows = append(rows, t.info())
		}
	}
	return rows
}

func lookupTask(slug string) (draftTool, bool) {
	for _, t := range draftTools {
		if slug == t.slug {
			return t, true
		}
	}
	return draftTool{}, false
}

type taskFlags struct {
	dingNode, dingID, dingRange              string
	taskInput, taskAgainst, taskID, taskDate string
	taskDryRun, taskDraft                    bool
}

func taskInputFlags(fs *flag.FlagSet, f *commandFlags) {
	fs.StringVar(&f.taskInput, "input", "", "本地 UTF-8 输入文件")
	fs.StringVar(&f.taskInput, "input-file", "", "与 --input 相同")
	fs.StringVar(&f.taskAgainst, "against", "", "对账用的第二个 CSV 文件")
	fs.StringVar(&f.taskID, "request-id", "", "本地请求编号，请勿使用敏感信息")
}

func taskSourceFlags(fs *flag.FlagSet, f *commandFlags) {
	taskInputFlags(fs, f)
	fs.StringVar(&f.dingNode, "dingtalk-sheet", "", "晨会可选钉钉文档 ID，显式使用 dws 联网只读")
	fs.StringVar(&f.dingID, "sheet-id", "", "钉钉工作表 ID")
	fs.StringVar(&f.dingRange, "range", "", "含表头的钉钉范围，如 A1:D20")
}

func taskRunFlags(fs *flag.FlagSet, f *commandFlags) {
	taskSourceFlags(fs, f)
	fs.BoolVar(&f.taskDryRun, "dry-run", false, "仅预览，不读文件内容或保存记录")
	fs.BoolVar(&f.taskDraft, "draft", true, "生成本地草稿（默认），不会外发")
	fs.StringVar(&f.taskDate, "date", "", "草稿日期 YYYY-MM-DD，默认本地当天")
}

func taskCommands() []cliCommand {
	out := []string{"ok", "slug", "request_id", "status", "date", "counts", "draft", "replayed", "next", "sources"}
	return []cliCommand{
		{Name: "tool list", Aliases: []string{"tool ls"}, Args: "[关键词…]", Summary: "列出本地工具", Output: []string{"ok", "total", "items"}},
		{Name: "tool schema", Args: "<slug>", Summary: "查看工具参数", Output: []string{"ok", "tool", "flags", "example", "max_bytes"}},
		{Name: "tool status", Args: "[slug]", Summary: "检查工具可用性", Output: []string{"ok", "total", "items"}},
		{Name: "tool prepare", Args: "<slug>", Summary: "预览草稿任务", Flags: taskRunFlags, Output: []string{"ok", "slug", "status", "input", "against", "network", "write", "next", "next_args", "source", "execution_network"}},
		{Name: "tool run", Args: "<slug>", Summary: "运行本地工具", Write: true, Flags: taskRunFlags, Output: out},
		{Name: "run", Args: "<slug>", Summary: "生成本地草稿", Write: true, Flags: taskRunFlags, Output: out},
		{Name: "resume", Args: "[request-id]", Summary: "恢复草稿任务", Write: true, Flags: taskSourceFlags, Output: out},
		{Name: "result", Args: "[request-id]", Summary: "查看本地结果", Flags: taskInputFlags, Output: out},
	}
}

func taskFailure(code, message, hint string) cliCodeError {
	return cliCodeError{ExitCode: 1, Code: code, Message: message, Hint: hint}
}

func unknownTask() error {
	return taskFailure("TOOL_NOT_FOUND", "该标识没有内置的本地执行器", "运行 yue tool list。团队技能可通过 yue skills show 查看，由助手按需解读。")
}

func (c *cliRunner) executeTask(ctx context.Context, a *Agent, cmd string, pos []string, f commandFlags) error {
	switch cmd {
	case "tool list", "tool status":
		query := strings.Join(pos, " ")
		rows := taskCatalog(query)
		if cmd == "tool status" && len(pos) > 0 {
			t, ok := lookupTask(query)
			if !ok {
				return unknownTask()
			}
			rows = []cliObject{t.info()}
		}
		for _, row := range rows {
			if cmd == "tool status" {
				row["status"] = "ready"
				row["requires_login"] = false
			}
			fmt.Fprintf(c.human, "%s  %s  %s\n", row["slug"], row["name"], row["summary"])
		}
		if cmd == "tool status" {
			fmt.Fprintln(c.human, "默认离线使用。未检查输入文件或办公账号。")
		}
		if len(rows) == 0 {
			fmt.Fprintln(c.human, "未找到匹配的内置工具。")
		}
		c.result = cliObject{"ok": true, "total": len(rows), "items": rows}
		return nil
	case "resume", "result":
		if len(pos) > 1 || len(pos) == 1 && f.taskID != "" {
			return taskFailure("TASK_ID_INVALID", "请仅提供一个请求编号", "可省略编号查看最近一次任务。")
		}
		if len(pos) == 1 {
			if pos[0] == "" {
				return invalidTaskID()
			}
			f.taskID = pos[0]
		}
		return c.runDraft(ctx, a, cmd, draftTool{}, f.taskFlags)
	}
	if len(pos) != 1 {
		return unknownTask()
	}
	t, ok := lookupTask(pos[0])
	if !ok {
		return unknownTask()
	}
	if cmd == "tool schema" {
		fs := flag.NewFlagSet("run", flag.ContinueOnError)
		taskRunFlags(fs, &commandFlags{})
		flags := slices.DeleteFunc(describeFlags(fs), func(flag cliFlagInfo) bool {
			switch flag.Name {
			case "against":
				return t.slug != "sheet-reconcile"
			case "dingtalk-sheet", "sheet-id", "range":
				return t.slug != "ke-hu-chen-hui"
			}
			return false
		})
		c.result = cliObject{"ok": true, "tool": t.info(), "flags": flags, "example": t.example, "max_bytes": maxTaskBytes}
		fmt.Fprintf(c.human, "%s（%s）\n%s\n%s\n%s\n", t.name, t.slug, t.summary, t.input, t.example)
		for _, flag := range flags {
			fmt.Fprintf(c.human, "  --%s  %s\n", flag.Name, flag.Usage)
		}
		return nil
	}
	if !f.taskDraft {
		return taskFailure("TASK_DRAFT_REQUIRED", "本地工具仅支持生成草稿", "请使用 --draft，或省略此参数。")
	}
	if f.taskDate != "" {
		if _, err := time.Parse(time.DateOnly, f.taskDate); err != nil {
			return taskFailure("TASK_DATE_INVALID", "日期无效", "使用 --date YYYY-MM-DD。")
		}
	}
	if f.taskAgainst != "" && t.slug != "sheet-reconcile" {
		return taskFailure("TASK_ARGUMENT_INVALID", "仅对账工具支持 --against", "运行 yue tool schema "+t.slug+" 查看参数。")
	}
	if cmd == "tool prepare" || f.taskDryRun {
		sheet, err := f.dingSource()
		if err != nil {
			return err
		}
		if f.taskID != "" && !taskIDPattern.MatchString(f.taskID) {
			return invalidTaskID()
		}
		if sheet.node != "" {
			if t.slug != "ke-hu-chen-hui" {
				return sheetToolError()
			}
			c.previewSheet(t, sheet)
			return nil
		}
		status := "planned"
		next := "核对文件后使用 yue run 执行，移除 --dry-run。"
		args := []string{"run", t.slug, "--draft"}
		if f.taskInput == "" {
			status = "needs_input"
			next = t.example
			args = nil
		} else {
			args = append(args, "--input", f.taskInput)
			if f.taskAgainst != "" {
				args = append(args, "--against", f.taskAgainst)
			}
			if f.taskDate != "" {
				args = append(args, "--date", f.taskDate)
			}
			if f.taskID != "" {
				args = append(args, "--request-id", f.taskID)
			}
		}
		c.result = cliObject{"ok": true, "slug": t.slug, "status": status, "input": f.taskInput, "against": f.taskAgainst, "network": false, "write": false, "next": next, "next_args": args}
		fmt.Fprintf(c.human, "%s · 仅预览，不读取内容、不保存记录、不联网。\n%s\n", t.name, t.input)
		for _, p := range []string{f.taskInput, f.taskAgainst} {
			if p != "" {
				fmt.Fprintf(c.human, "拟读取 %q\n", p)
			}
		}
		fmt.Fprintln(c.human, next)
		return nil
	}
	return c.runDraft(ctx, a, cmd, t, f.taskFlags)
}

const (
	maxTaskBytes     = 1 << 20
	taskHistoryLimit = 128
)

var taskIDPattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)

func invalidTaskID() error {
	return taskFailure("TASK_ID_INVALID", "请求编号无效", "以字母或数字开头，限 64 个英文字母、数字、点、下划线或短横线。")
}

// A receipt never includes filenames, source rows, document text or draft content.
// Replay requires the user to supply the original inputs. The CLI writer lock
// serializes mutations, and atomic replacement keeps results readable on a crash.
type draftReceipt struct {
	ID        string         `json:"request_id"`
	Slug      string         `json:"slug"`
	Date      string         `json:"date"`
	Status    string         `json:"status"`
	Digest    string         `json:"digest,omitempty"`
	Counts    map[string]int `json:"counts,omitempty"`
	SheetHash string         `json:"sheet_hash,omitempty"`
	Failure   string         `json:"failure,omitempty"`
}

func taskStateError() error {
	return taskFailure("TASK_STATE_UNAVAILABLE", "无法读取或保存本地任务记录", "请检查工作台状态目录的文件和权限。")
}

func loadReceipts(path string) ([]draftReceipt, error) {
	st, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil || !st.Mode().IsRegular() {
		return nil, taskStateError()
	}
	var history []draftReceipt
	if readJSON(path, &history) != nil || len(history) > taskHistoryLimit {
		return nil, taskStateError()
	}
	for _, r := range history {
		_, known := lookupTask(r.Slug)
		_, dateErr := time.Parse(time.DateOnly, r.Date)
		if !known || !taskIDPattern.MatchString(r.ID) || dateErr != nil ||
			r.SheetHash != "" && (r.Slug != "ke-hu-chen-hui" || !protocol.IsSHA256(r.SheetHash)) ||
			!slices.Contains([]string{"running", "completed", "failed"}, r.Status) ||
			(r.Status == "completed" || r.Digest != "") && !protocol.IsSHA256(r.Digest) {
			return nil, taskStateError()
		}
	}
	return history, nil
}

func taskInput(path string) ([]byte, error) {
	fail := taskFailure("TASK_INPUT_INVALID", "输入必须是本地 UTF-8 常规文件，非空且不超过 1 MiB", "核对文件及读取权限，使用 --input 指定输入。")
	if strings.HasPrefix(path, "\\\\") || strings.HasPrefix(path, "//") {
		return nil, fail
	}
	st, err := os.Lstat(path)
	if err != nil || !st.Mode().IsRegular() || st.Size() > maxTaskBytes {
		return nil, fail
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, fail
	}
	defer file.Close()
	if opened, err := file.Stat(); err != nil || !os.SameFile(st, opened) || !opened.Mode().IsRegular() {
		return nil, fail
	}
	raw, err := io.ReadAll(io.LimitReader(file, maxTaskBytes+1))
	if err != nil || len(raw) > maxTaskBytes || !utf8.Valid(raw) || len(raw) == 0 || slices.Contains(raw, byte(0)) {
		return nil, fail
	}
	return raw, nil
}

func (c *cliRunner) runDraft(ctx context.Context, a *Agent, cmd string, t draftTool, f taskFlags) error {
	if f.taskID != "" && !taskIDPattern.MatchString(f.taskID) {
		return invalidTaskID()
	}
	path := filepath.Join(a.Dir, "draft-receipts.json")
	history, err := loadReceipts(path)
	if err != nil {
		return err
	}
	existing := cmd == "resume" || cmd == "result"
	if f.taskID == "" {
		if !existing {
			f.taskID = uuid.NewString()
		} else if len(history) > 0 {
			f.taskID = history[0].ID
		}
	}
	i := slices.IndexFunc(history, func(r draftReceipt) bool { return r.ID == f.taskID })
	conflict := cliCodeError{ExitCode: 3, Code: "TASK_REQUEST_CONFLICT", Message: "该请求编号已用于其他任务、日期或文件内容", Hint: "原任务请提供相同内容。新任务请使用新的 --request-id。"}
	rec := draftReceipt{ID: f.taskID, Slug: t.slug, Date: f.taskDate}
	if i >= 0 {
		rec = history[i]
		if !existing && (t.slug != rec.Slug || f.taskDate != "" && f.taskDate != rec.Date) {
			return conflict
		}
		t, _ = lookupTask(rec.Slug)
	} else if existing {
		return taskFailure("TASK_NOT_FOUND", "没有找到本地任务记录", "运行 yue tool list 查看可执行工具，或核对编号及状态目录。")
	}
	sheet, err := f.dingSource()
	if err != nil {
		return err
	}
	if sheet.node != "" && rec.Slug != "ke-hu-chen-hui" {
		return sheetToolError()
	}
	if i < 0 {
		rec.SheetHash = sheet.fingerprint()
	}
	if rec.SheetHash != sheet.fingerprint() && (cmd != "result" || f.taskInput != "") {
		if cmd == "resume" && sheet.node == "" {
			return taskFailure("TASK_SHEET_REQUIRED", "恢复钉钉任务需要重新指定同一范围", "请提供 "+sheetSelectorHint+"。")
		}
		return conflict
	}
	if rec.Date == "" {
		rec.Date = time.Now().Format(time.DateOnly)
	}
	if f.taskAgainst != "" && (rec.Slug != "sheet-reconcile" || f.taskInput == "") {
		return taskFailure("TASK_ARGUMENT_INVALID", "仅在对账时随 --input 使用 --against", "运行 yue tool schema sheet-reconcile 查看示例。")
	}
	out := cliObject{"ok": true, "slug": rec.Slug, "request_id": rec.ID, "date": rec.Date, "status": rec.Status, "counts": rec.Counts, "replayed": false}
	inputHint := "--input <文件>"
	if rec.SheetHash != "" {
		inputHint = sheetSelectorHint
		out["source"] = "dingtalk_sheet"
	}
	if cmd == "result" && (f.taskInput == "" || rec.Status != "completed") {
		action := "yue resume " + rec.ID + " " + inputHint
		if rec.Status == "completed" && rec.SheetHash == "" {
			action = "yue result " + rec.ID + " --input <原文件>"
		}
		if rec.Failure != "" {
			out["failure_code"] = rec.Failure
		}
		out["next"] = action
		c.result = out
		fmt.Fprintf(c.human, "%s  %s  %s  %s\n", rec.ID, t.name, rec.Date, rec.Status)
		for _, key := range slices.Sorted(maps.Keys(rec.Counts)) {
			fmt.Fprintf(c.human, "%s %d\n", key, rec.Counts[key])
		}
		if rec.Failure != "" {
			fmt.Fprintln(c.human, rec.Failure)
		}
		fmt.Fprintln(c.human, action)
		return nil
	}
	if f.taskInput == "" && sheet.node == "" {
		return taskFailure("TASK_INPUT_REQUIRED", "需要指定本地文件", "请添加 --input <文件>。输入格式见 yue tool schema "+t.slug+"。")
	}
	if i >= 0 && rec.Status != "completed" && cmd != "resume" {
		return cliCodeError{ExitCode: 3, Code: "TASK_RESUME_REQUIRED", Message: "请求编号已有未完成的任务", Hint: "运行 yue resume " + rec.ID + " " + inputHint + " 继续。"}
	}
	replay := rec.Status == "completed"
	save := func() error {
		if i >= 0 {
			history = slices.Delete(history, i, i+1)
		}
		history = append([]draftReceipt{rec}, history...)
		history = history[:min(len(history), taskHistoryLimit)]
		i = 0
		if writeJSON(path, history) != nil {
			return taskStateError()
		}
		return nil
	}
	fail := func(err error) error {
		if replay {
			return err
		}
		var ce cliCodeError
		if !errors.As(err, &ce) {
			ce = taskFailure("TASK_FORMAT_INVALID", err.Error(), "请核对格式，参见 yue tool schema "+t.slug+"。")
		}
		rec.Status = "failed"
		rec.Failure = ce.Code
		if e := save(); e != nil {
			return e
		}
		ce.Hint += " 继续任务请运行 yue resume " + rec.ID + " " + inputHint + "。"
		ce.Extra = cliObject{"request_id": rec.ID, "status": "failed", "slug": rec.Slug}
		return ce
	}
	var src, other []byte
	var table draftTable
	var digest string
	if sheet.node != "" {
		table, digest, err = sheet.read(ctx)
		if err != nil {
			return fail(err)
		}
	} else {
		src, err = taskInput(f.taskInput)
		if err != nil {
			return fail(err)
		}

		if f.taskAgainst != "" {
			other, err = taskInput(f.taskAgainst)
			if err != nil {
				return fail(err)
			}
		}
		// Hash each body separately to distinguish A+B from a single concatenation.
		digest = protocol.SHA([]byte(protocol.SHA(src) + protocol.SHA(other)))
	}
	if rec.Digest != "" && rec.Digest != digest {
		return conflict
	}
	if !replay {
		rec.Status, rec.Failure, rec.Digest = "running", "", digest
		if err := save(); err != nil {
			return err
		}
	}
	cancelled := taskFailure("TASK_INTERRUPTED", "任务已中断", "请重新提供原始文件。")
	if ctx.Err() != nil {
		return fail(cancelled)
	}
	var draft localDraft
	if sheet.node != "" {
		draft, err = renderMorning(table, rec.Date)
	} else {
		draft, err = t.render(src, other, rec.Date)
	}
	if err != nil {
		// Validation failures are recoverable with corrected input via resume.
		rec.Digest = ""
		return fail(err)
	}
	if ctx.Err() != nil {
		return fail(cancelled)
	}
	if !replay {
		rec.Status, rec.Counts = "completed", draft.counts
		if err := save(); err != nil {
			return err
		}
	}
	out["status"], out["counts"], out["draft"], out["replayed"] = "completed", draft.counts, draft.text, replay
	sources := []string{filepath.Base(f.taskInput)}
	if sheet.node != "" {
		sources = []string{"钉钉工作表 " + sheet.area}
	} else if f.taskAgainst != "" {
		sources = append(sources, filepath.Base(f.taskAgainst))
	}
	out["sources"] = sources
	out["next"] = "yue result " + rec.ID
	c.result = out
	fmt.Fprintf(c.human, "%s\n来源 A %q", draft.text, sources[0])
	if f.taskAgainst != "" {
		fmt.Fprintf(c.human, " · B %q", filepath.Base(f.taskAgainst))
	}
	fmt.Fprintf(c.human, "\n仅生成草稿，未外发。任务编号 %s\n", rec.ID)
	return nil
}
