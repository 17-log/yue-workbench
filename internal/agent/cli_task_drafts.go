package agent

import (
	"bytes"
	"encoding/csv"
	"errors"
	"fmt"
	"html"
	"io"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const maxDraftRows = 5000

// Treat all source text as data, including Markdown links and terminal escapes.
var draftEscaper = strings.NewReplacer("\\", "\\\\", "|", "\\|", "[", "\\[", "]", "\\]", "`", "\\`", "*", "\\*", "_", "\\_", "~", "\\~")

func draftText(s string) string {
	clean := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return ' '
		}
		return r
	}, s)
	return draftEscaper.Replace(html.EscapeString(strings.Join(strings.Fields(clean), " ")))
}

func draftBody(data []byte) string {
	return strings.TrimPrefix(string(data), "\ufeff")
}

type draftRow struct {
	line   int
	fields []string
}

type draftTable struct {
	columns map[string]int
	rows    []draftRow
}

func draftHeader(s string) string {
	return strings.ToLower(strings.Join(strings.Fields(strings.TrimSpace(s)), "_"))
}

func parseDraftTable(data []byte, source string) (draftTable, error) {
	t := draftTable{columns: map[string]int{}}
	reader := csv.NewReader(bytes.NewReader(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))))
	for {
		fields, err := reader.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			var pe *csv.ParseError
			if errors.As(err, &pe) {
				return t, fmt.Errorf("表 %s 第 %d 行 CSV 引号或列数有误", source, pe.Line)
			}
			return t, fmt.Errorf("表 %s CSV 格式有误", source)
		}
		line, _ := reader.FieldPos(0)
		if len(fields) > 256 || len(t.rows) >= maxDraftRows {
			return t, fmt.Errorf("表 %s 超出 256 列或 %d 行的限制", source, maxDraftRows)
		}
		if len(t.columns) == 0 {
			for i, v := range fields {
				name := draftHeader(v)
				if _, exists := t.columns[name]; name == "" || exists {
					return t, fmt.Errorf("表 %s 含空表头或重复表头", source)
				}
				t.columns[name] = i
			}
			continue
		}
		t.rows = append(t.rows, draftRow{line: line, fields: fields})
	}
	if len(t.rows) == 0 {
		return t, fmt.Errorf("表 %s 至少需要一行表头及一行数据", source)
	}
	return t, nil
}

func (t draftTable) column(names ...string) int {
	for _, name := range names {
		if i, ok := t.columns[name]; ok {
			return i
		}
	}
	return -1
}
func (r draftRow) cell(i int) string {
	if i < 0 {
		return ""
	}
	return strings.TrimSpace(r.fields[i])
}

func draftSections(title, date string, labels []string, groups [][]string, counts map[string]int) localDraft {
	var text strings.Builder
	fmt.Fprintf(&text, "# %s草稿 · %s\n", title, date)
	for i, rows := range groups {
		if len(rows) == 0 {
			continue
		}
		fmt.Fprintf(&text, "\n## %s（%d）\n", labels[i], len(rows))
		for _, row := range rows {
			fmt.Fprintf(&text, "- %s\n", row)
		}
	}
	return localDraft{text: text.String(), counts: counts}
}

func morningDraft(data, _ []byte, date string) (localDraft, error) {
	t, err := parseDraftTable(data, "A")
	if err != nil {
		return localDraft{}, err
	}
	return renderMorning(t, date)
}

func renderMorning(t draftTable, date string) (localDraft, error) {
	name := t.column("客户", "客户名称", "客户名", "姓名", "customer", "customer_name", "name", "client")
	due := t.column("跟进日期", "下次跟进", "下次跟进日期", "跟进截止日", "截止日期", "到期日", "日期", "due", "due_date", "date", "followup_date", "next_follow_up", "next_followup")
	stage := t.column("进展", "进度", "阶段", "状态", "当前阶段", "跟进进展", "备注", "status", "stage", "notes", "progress")
	next := t.column("下一步", "跟进动作", "计划", "待办", "下一步行动", "action", "next", "next_action", "next_step")
	risk := t.column("风险", "卡点", "风险提醒", "risk", "blocker")
	owner := t.column("负责人", "跟进人", "owner", "assignee")
	if name < 0 || max(due, stage, next, risk) < 0 {
		return localDraft{}, errors.New("需要客户列，以及跟进日期、进展、下一步或风险中的至少一列")
	}
	groups := make([][]string, 4)
	byName := make(map[string]int)
	for _, r := range t.rows {
		byName[r.cell(name)]++
	}
	counts := map[string]int{"rows": len(t.rows), "today": 0, "overdue": 0, "unverified": 0, "later": 0}
	for _, r := range t.rows {
		group := 2
		d := r.cell(due)
		if _, e := time.Parse(time.DateOnly, d); e == nil {
			switch {
			case d == date:
				group = 0
			case d < date:
				group = 1
			default:
				group = 3
			}
		}
		line := draftText(r.cell(name))
		if line == "" {
			line = "客户待补充"
			group = 2
		} else if byName[r.cell(name)] > 1 {
			line += "（多条记录，需核对）"
		}
		if group == 2 && d == "" {
			line += " · 日期待补充"
		}
		for _, pair := range []struct {
			label string
			col   int
		}{{"跟进日", due}, {"进展", stage}, {"下一步", next}, {"风险", risk}, {"负责人", owner}} {
			if value := draftText(r.cell(pair.col)); value != "" {
				line += " · " + pair.label + " " + value
			}
		}
		counts[[]string{"today", "overdue", "unverified", "later"}[group]]++
		groups[group] = append(groups[group], fmt.Sprintf("%s （A 第 %d 行）", line, r.line))
	}
	return draftSections("客户晨会", date, []string{"今日到期", "逾期", "待核实", "后续跟进"}, groups, counts), nil
}

func weeklyDraft(data, _ []byte, date string) (localDraft, error) {
	groups := make([][]string, 5)
	counts := map[string]int{}
	labels := []string{"已完成", "进行中", "风险与协同", "下周计划", "待核实"}
	ids := []string{"done", "in_progress", "risks", "plans", "unverified"}
	for i, line := range strings.Split(draftBody(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if counts["rows"] >= maxDraftRows {
			return localDraft{}, fmt.Errorf("周报超过 %d 行的限制", maxDraftRows)
		}
		// Classify explicit tags only. Unlabelled lines do not imply completion.
		tag, _, _ := strings.Cut(strings.ReplaceAll(strings.TrimLeft(line, "-* #"), "：", ":"), ":")
		group := 4
		switch strings.ToLower(strings.TrimSpace(tag)) {
		case "已完成", "完成", "done", "completed":
			group = 0
		case "进行中", "进展", "in progress", "progress":
			group = 1
		case "风险", "延期", "风险与协同", "协同", "阻塞", "risk", "blocked":
			group = 2
		case "下周", "计划", "下周计划", "plan", "next week":
			group = 3
		}
		counts[ids[group]]++
		counts["rows"]++
		groups[group] = append(groups[group], fmt.Sprintf("%s （A 第 %d 行）", draftText(line), i+1))
	}
	if counts["rows"] == 0 {
		return localDraft{}, errors.New("周报至少需要一条非空记录")
	}
	return draftSections("周报", date, labels, groups, counts), nil
}

// Fixed-point cents, no binary floating point or implicit rounding.
func draftCents(raw string) (int64, bool) {
	number, negative := strings.CutPrefix(raw, "-")
	whole, fraction, hasDot := strings.Cut(number, ".")
	if len(whole) == 0 || len(whole) > 15 || (hasDot && fraction == "") || len(fraction) > 2 {
		return 0, false
	}
	digits := whole + fraction + strings.Repeat("0", 2-len(fraction))
	for _, c := range digits {
		if c < '0' || c > '9' {
			return 0, false
		}
	}
	cents, err := strconv.ParseInt(digits, 10, 64)
	if negative {
		cents = -cents
	}
	return cents, err == nil
}

func moneyText(cents int64) string {
	if cents < 0 {
		return "-" + moneyText(-cents)
	}
	return fmt.Sprintf("%d.%02d", cents/100, cents%100)
}

type draftAmount struct {
	refs  []string
	cents int64
	valid bool
}

func moneyColumn(t draftTable, col int, source string) (map[string]draftAmount, error) {
	id := t.column("编号", "订单号", "订单编号", "单号", "id", "order_id", "key", "sku")
	if id < 0 || col < 0 {
		return nil, fmt.Errorf("表 %s 缺少编号或金额列", source)
	}
	rows := make(map[string]draftAmount)
	for _, r := range t.rows {
		key := r.cell(id)
		if key == "" {
			return nil, fmt.Errorf("表 %s 第 %d 行编号为空", source, r.line)
		}
		v := rows[key]
		v.refs = append(v.refs, fmt.Sprintf("%s 第 %d 行", source, r.line))
		v.cents, v.valid = draftCents(r.cell(col))
		rows[key] = v
	}
	return rows, nil
}

func reconcileDraft(data, other []byte, date string) (localDraft, error) {
	a, err := parseDraftTable(data, "A")
	if err != nil {
		return localDraft{}, err
	}
	b, src := a, "A"
	colA, colB := a.column("应收", "应收金额", "预期", "expected", "amount_a"), a.column("实收", "实收金额", "实际", "actual", "amount_b")
	if other != nil {
		b, err = parseDraftTable(other, "B")
		if err != nil {
			return localDraft{}, err
		}
		src = "B"
		colA, colB = a.column("金额", "amount", "应收", "expected"), b.column("金额", "amount", "实收", "actual")
	}
	left, err := moneyColumn(a, colA, "A")
	if err != nil {
		return localDraft{}, err
	}
	right, err := moneyColumn(b, colB, src)
	if err != nil {
		return localDraft{}, err
	}
	keys := make([]string, 0, len(left)+len(right))
	for k := range left {
		keys = append(keys, k)
	}
	for k := range right {
		if _, ok := left[k]; !ok {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	groups := make([][]string, 4)
	counts := map[string]int{"rows": len(a.rows), "keys": len(keys), "matched": 0, "different": 0, "missing": 0, "duplicate": 0, "invalid": 0}
	if other != nil {
		counts["rows"] += len(b.rows)
	}
	for _, key := range keys {
		first, one := left[key]
		second, two := right[key]
		line := draftText(key)
		refs := strings.Join(first.refs, "、")
		if other != nil {
			if one && two {
				refs += "、"
			}
			refs += strings.Join(second.refs, "、")
		}
		group := 0
		switch {
		case !one || !two:
			group = 1
			line += " · 缺少表 "
			if !one {
				line += "A"
			} else {
				line += "B"
			}
			counts["missing"]++
			if len(first.refs) > 1 || len(second.refs) > 1 {
				line += " · 已有表中编号重复"
				counts["duplicate"]++
			}
		case len(first.refs) > 1 || len(second.refs) > 1:
			group = 2
			line += " · 编号重复，未自动汇总"
			counts["duplicate"]++
		case !first.valid || !second.valid:
			group = 3
			line += " · 金额为空或格式有误"
			counts["invalid"]++
		case first.cents == second.cents:
			counts["matched"]++
			continue
		default:
			line += fmt.Sprintf(" · %s − %s = %s", moneyText(first.cents), moneyText(second.cents), moneyText(first.cents-second.cents))
			counts["different"]++
		}
		groups[group] = append(groups[group], fmt.Sprintf("%s （%s）", line, refs))
	}
	result := draftSections("表格对账", date, []string{"金额差异", "缺失记录", "重复记录", "待核实金额"}, groups, counts)
	result.text += fmt.Sprintf("\n共核对 %d 个编号，金额一致 %d 个。按同一单位精确到分，差额为前者减后者。\n", len(keys), counts["matched"])
	return result, nil
}
