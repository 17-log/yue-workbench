package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

func (c *cliRunner) agentSetup(a *Agent, f commandFlags) error {
	var targets, titles []string
	for _, raw := range splitCSV(f.targets) {
		id := normalizeClientID(raw)
		if id != "codex" && id != "claude_code" && id != "cursor" {
			return fmt.Errorf("不支持的目标 %q，请选择 codex、claude_code 或 cursor", raw)
		}
		if !slices.Contains(targets, id) {
			targets = append(targets, id)
		}
	}
	if len(targets) == 0 {
		return cliCodeError{ExitCode: 1, Code: "AGENT_TARGET_REQUIRED", Message: "请指定要配置的 AI 客户端", Hint: "使用 --target codex、claude_code 或 cursor，多个目标用逗号分隔。"}
	}
	home, err := a.userHomeDir()
	if err != nil {
		return err
	}
	var rows []cliObject
	for _, id := range targets {
		_, title, root, _ := a.resolveSkillTargetDir(home, id)
		paths, changed, err := a.setupMetaSkill(home, id, root, f.apply)
		if err != nil {
			return err
		}
		var allowlist any
		var rules bool
		if os.Getenv("YUE_NO_CLI_ALLOWLIST") != "1" {
			switch id {
			case "codex":
				allowlist = codexRulesPath(home)
				if f.apply {
					rules, err = updateCodexRules(home, false)
				} else {
					rules, err = codexRulesChange(home, false, false)
				}
			case "claude_code":
				path := filepath.Join(home, ".claude", "settings.json")
				allowlist = path
				rules, err = a.setupClaudeRules(home, path, f.apply)
			}
			if err != nil {
				return err
			}
		}
		titles = append(titles, title)
		rows = append(rows, cliObject{"target": id, "skill_paths": paths, "allowlist": allowlist, "changed": changed || rules})
		fmt.Fprintln(c.human, title, map[bool]string{true: "更新技能或规则", false: "无需更改"}[changed || rules])
	}
	next := "请重启或新开一个 " + strings.Join(titles, " / ") + " 会话"
	c.result = cliObject{"ok": true, "applied": f.apply, "targets": rows, "next": next}
	if !f.apply {
		next = "仅预览，添加 --apply 以应用更改。"
	}
	fmt.Fprintln(c.human, next)
	return nil
}

func (a *Agent) setupClaudeRules(home, path string, apply bool) (bool, error) {
	if linkedPath(home, path) {
		return false, nil
	}
	raw, err := readRegularFileOptional(path)
	if err != nil {
		return false, err
	}
	doc := cliObject{}
	if len(bytes.TrimSpace(raw)) > 0 {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		if !json.Valid(raw) || dec.Decode(&doc) != nil || doc == nil {
			return false, errors.New("Claude Code 设置不是有效的 JSON 对象")
		}
	}
	ledger, err := a.readMultiClientLedger()
	if err != nil {
		return false, err
	}
	if ledger.Clients["claude_code"] == nil {
		ledger.Clients["claude_code"] = &syncClientRecord{}
	}
	changed := mergeClaudeRules(doc, ledger.Clients["claude_code"])
	if !changed || !apply {
		return changed, nil
	}
	data, err := json.MarshalIndent(doc, "", "  ")
	if err != nil {
		return false, err
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return false, err
	}
	if err := atomic(path, raw, append(data, '\n')); err != nil {
		return false, err
	}
	return true, a.saveMultiClientLedger(ledger)
}
