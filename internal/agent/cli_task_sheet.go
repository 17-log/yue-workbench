package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/17-log/yue-workbench/protocol"
)

// DingTalk is opt-in on each read. Never infer a document, sheet or region.
type dingSheet struct {
	node, id, area           string
	left, top, width, height int
}

var (
	sheetToken = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,127}$`)
	sheetArea  = regexp.MustCompile(`^([A-Z]{1,3})([1-9][0-9]{0,6}):([A-Z]{1,3})([1-9][0-9]{0,6})$`)
)

func sheetColumn(column string) int {
	n := 0
	for _, b := range column {
		n = n*26 + int(b-'A'+1)
	}
	return n
}

func (f taskFlags) dingSource() (dingSheet, error) {
	if f.dingNode == "" && f.dingID == "" && f.dingRange == "" {
		return dingSheet{}, nil
	}
	usage := taskFailure("TASK_SHEET_INVALID", "钉钉晨会需要明确的文档 ID、工作表 ID 和含表头的 A1 范围", "仅使用 --dingtalk-sheet NODE_ID --sheet-id SHEET_ID --range A1:D20，不能同时提供本地文件。")
	area := strings.ToUpper(f.dingRange)
	match := sheetArea.FindStringSubmatch(area)
	if f.taskInput != "" || f.taskAgainst != "" || !sheetToken.MatchString(f.dingNode) || !sheetToken.MatchString(f.dingID) || match == nil {
		return dingSheet{}, usage
	}
	top, _ := strconv.Atoi(match[2])
	bottom, _ := strconv.Atoi(match[4])
	left, right := sheetColumn(match[1]), sheetColumn(match[3])
	width, height := right-left+1, bottom-top+1
	if width < 2 || width > 256 || height < 2 || height > maxDraftRows+1 || width*height > 30000 || right > 16384 || bottom > 1048576 {
		return dingSheet{}, usage
	}
	return dingSheet{f.dingNode, f.dingID, area, left, top, width, height}, nil
}

func (s dingSheet) fingerprint() string {
	if s.node == "" {
		return ""
	}
	return protocol.SHA([]byte("dws/" + s.node + "/" + s.id + "/" + s.area))
}

const sheetSelectorHint = "--dingtalk-sheet NODE_ID --sheet-id SHEET_ID --range A1:D20"

func (c *cliRunner) previewSheet(t draftTool, s dingSheet) {
	next := "将使用当前 dws 个人授权只读所选范围。核对目标后运行 yue run，移除 --dry-run。"
	c.result = cliObject{"ok": true, "status": "planned", "slug": t.slug, "source": "dingtalk_sheet", "range": s.area, "network": false, "execution_network": true, "write": false, "next": next}
	fmt.Fprintf(c.human, "仅预览，尚未运行 dws。钉钉工作表范围 %s（%d 行、%d 列）。\n%s\n", s.area, s.height, s.width, next)
}

// Do not forward child stderr, partial output, or provider errors containing
// material, paths or identifiers. Never start an auth or installation command.
type sheetBuffer struct{ data bytes.Buffer }

func (w *sheetBuffer) Write(p []byte) (int, error) {
	if w.data.Len()+len(p) > 4<<20 {
		return 0, errors.New("sheet output too large")
	}
	return w.data.Write(p)
}

var makeSheetCommand = officeCommand

func (s dingSheet) read(ctx context.Context) (draftTable, string, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd, err := makeSheetCommand(ctx, "dws", "sheet", "+read", "--node", s.node, "--sheet-id", s.id, "--range", s.area, "--value-render-option", "formatted_value", "--format", "json")
	if err != nil {
		return draftTable{}, "", taskFailure("TASK_DWS_UNAVAILABLE", "未找到可用的钉钉命令行", "请检查 dws 的安装和 PATH。也可另建任务使用本地 CSV。")
	}
	var out sheetBuffer
	cmd.Stdout = &out
	cmd.Stderr = io.Discard
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return draftTable{}, "", taskFailure("TASK_DWS_TIMEOUT", "钉钉只读查询超时或中断", "请核对网络和读取范围。")
		}
		return draftTable{}, "", taskFailure("TASK_DWS_FAILED", "钉钉只读查询失败", "检查 dws 版本、个人授权及所选工作表的读取权限。")
	}
	return s.decode(out.data.Bytes())
}

type sheetReadEnvelope struct {
	OK       bool   `json:"ok"`
	Outcome  string `json:"outcome"`
	Identity string `json:"identity"`
	DryRun   bool   `json:"dry_run"`
	Error    any    `json:"error"`
	Data     struct {
		Complete bool               `json:"complete"`
		HasMore  *bool              `json:"hasMore"`
		Reasons  []string           `json:"truncationReasons"`
		Returned string             `json:"returnedRange"`
		Resolved string             `json:"resolvedRange"`
		Columns  []string           `json:"colIndices"`
		Rows     []int              `json:"rowIndices"`
		Cells    [][]map[string]any `json:"cells"`
	} `json:"data"`
}

// sheet +read returns a structured cell grid. Require explicit completion and
// exact contiguous coordinates, including blank rows, before using any cells.
func (s dingSheet) decode(raw []byte) (draftTable, string, error) {
	bad := taskFailure("TASK_SHEET_INCOMPLETE", "钉钉未返回可核对的完整表格", "请检查 dws sheet +read 的支持情况、表头、单元格格式与范围，或另用本地 CSV。")
	var env sheetReadEnvelope
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if !utf8.Valid(raw) || dec.Decode(&env) != nil || dec.Decode(new(any)) != io.EOF || !env.OK || env.Outcome != "success" || env.Error != nil || env.DryRun || env.Identity != "" && env.Identity != "user" {
		return draftTable{}, "", bad
	}
	d := env.Data
	if !d.Complete || d.HasMore == nil || *d.HasMore || d.Reasons == nil || len(d.Reasons) != 0 ||
		len(d.Columns) != s.width || len(d.Rows) != s.height || len(d.Cells) != s.height ||
		d.Returned != "" && d.Returned != s.area || d.Resolved != "" && d.Resolved != s.area {
		return draftTable{}, "", bad
	}
	for j, col := range d.Columns {
		if len(col) < 1 || len(col) > 3 || strings.Trim(col, "ABCDEFGHIJKLMNOPQRSTUVWXYZ") != "" || sheetColumn(col) != s.left+j {
			return draftTable{}, "", bad
		}
	}
	tab := draftTable{columns: make(map[string]int)}
	values := make([][]string, len(d.Cells))
	size := 0
	for i, row := range d.Cells {
		if d.Rows[i] != s.top+i || len(row) != s.width {
			return draftTable{}, "", bad
		}
		values[i] = make([]string, s.width)
		nonempty := false
		for j, cell := range row {
			if cell == nil {
				return draftTable{}, "", bad
			}
			value, found := cell["value"]
			if !found && len(cell) > 0 {
				return draftTable{}, "", bad
			}
			v := ""
			switch value.(type) {
			case string, json.Number, bool:
				v = fmt.Sprint(value)
			case nil:
			default:
				return draftTable{}, "", bad
			}
			size += len(v)
			if size > maxTaskBytes || strings.ContainsRune(v, '\x00') {
				return draftTable{}, "", bad
			}
			values[i][j] = v
			nonempty = nonempty || strings.TrimSpace(v) != ""
			if i == 0 {
				label := draftHeader(v)
				if _, exists := tab.columns[label]; label == "" || exists {
					return draftTable{}, "", bad
				}
				tab.columns[label] = j
			}
		}
		if i > 0 && nonempty {
			tab.rows = append(tab.rows, draftRow{d.Rows[i], values[i]})
		}
	}
	if len(tab.rows) == 0 {
		return draftTable{}, "", bad
	}
	body, _ := json.Marshal(values)
	return tab, protocol.SHA(body), nil
}

func sheetToolError() error {
	return taskFailure("TASK_SHEET_UNSUPPORTED", "仅客户晨会支持读取钉钉工作表", "请使用 yue run ke-hu-chen-hui 或改为本地文件。")
}
