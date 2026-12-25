package agent

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const fixtureInput = "速记.txt"
const fixtureOutput = "纪要.md"
const fixtureMarker = "YUE_FIXTURE_SOURCE"
const fixtureContents = fixtureMarker + "\n陈晨负责核对首批试点设备，11月30日提交设备清单。\n"
const fixtureReceipt = ".yue-fixture-output"

type sampleFixture struct {
	Slug, Label, Input, Contents, Output, Read, Write, Prompt string
	Required                                                  []string
}

var meetingFixture = sampleFixture{
	Slug: protocol.MeetingSkillSlug, Label: "会议纪要", Input: fixtureInput, Contents: fixtureContents, Output: fixtureOutput,
	Read: "read_notes", Write: "write_notes", Required: []string{"会议结论", "行动项", "陈晨", "11月30日"},
	Prompt: "YUE_SAMPLE_TOOL 这是部署验收的合成样例。请使用 $yue-meeting-notes 技能，先调用 yue_fixture 的 read_notes 获取会议速记，再调用 write_notes 保存纪要。产物必须含会议结论、行动项、陈晨和11月30日。只使用这两个验收工具。",
}

var documentFixture = sampleFixture{
	Slug: protocol.DocumentDigestSkillSlug, Label: "资料摘要", Input: "项目资料.md", Output: "资料摘要.md",
	Contents: "YUE_FIXTURE_DOCUMENT\n项目试用定于12月10日开始。有三个候选部门，实际参与人数待核实。\n",
	Read:     "read_document", Write: "write_summary", Required: []string{"关键要点", "待核实事项", "12月10日", "三个候选部门", "参与人数待核实"},
	Prompt: "YUE_SAMPLE_TOOL document-digest 这是合成项目资料验收。请使用 $yue-document-digest 技能，先调用 yue_fixture 的 read_document 读取资料，再调用 write_summary 保存 Markdown。包含标题「关键要点」和「待核实事项」，保留12月10日、三个候选部门，注明参与人数待核实。只使用这两个验收工具。",
}

func (f sampleFixture) writeWorkspace(dir string, skill []byte) error {
	if err := os.WriteFile(filepath.Join(dir, f.Input), []byte(f.Contents), 0600); err != nil {
		return err
	}
	git := filepath.Join(dir, ".git")
	if err := os.MkdirAll(git, 0700); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(git, "HEAD"), []byte("ref: refs/heads/main\n"), 0600); err != nil {
		return err
	}
	skillPath := filepath.Join(dir, ".agents", "skills", f.Slug)
	if err := os.MkdirAll(skillPath, 0700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(skillPath, "SKILL.md"), skill, 0600)
}

// RunSampleTools serves only the two files of a one-off synthetic sample.
// The MCP server has no listening network socket or shell execution tool.
func RunSampleTools(ctx context.Context, dir, nonce string, record bool, kind string) error {
	f := meetingFixture
	if kind == "document-digest" && !record {
		f = documentFixture
	} else if kind != "" {
		return errors.New("SAMPLE_WORKSPACE_INVALID")
	}
	if !filepath.IsAbs(dir) || !strings.HasPrefix(filepath.Base(dir), "sample-") || filepath.Base(filepath.Dir(dir)) != "validation" || len(nonce) != 43 {
		return errors.New("SAMPLE_WORKSPACE_INVALID")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	raw, err := root.ReadFile(".yue-fixture")
	if err != nil || string(raw) != protocol.SHA([]byte(nonce)) {
		return errors.New("SAMPLE_WORKSPACE_INVALID")
	}
	if record {
		info, err := root.Lstat(".yue-fixture")
		if err != nil || !info.Mode().IsRegular() {
			return errors.New("SAMPLE_WORKSPACE_INVALID")
		}
		deadline := info.ModTime().Add(protocol.DesktopSampleLifetime)
		if !deadline.After(time.Now()) {
			return errors.New("SAMPLE_WORKSPACE_EXPIRED")
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, deadline)
		defer cancel()
	} else if err = root.Remove(".yue-fixture"); err != nil {
		return err
	}
	s := mcp.NewServer(&mcp.Implementation{Name: "yue_fixture", Version: protocol.Version}, nil)
	var calls sync.Mutex
	readComplete := false
	type note struct {
		Content string `json:"content" jsonschema:"验收样例的 Markdown 内容"`
	}
	type writeResult struct {
		Path   string `json:"path"`
		Digest string `json:"sha256"`
	}
	mcp.AddTool(s, &mcp.Tool{Name: f.Read, Description: "读取当前验收目录中的固定合成输入 " + f.Input, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}},
		func(ctx context.Context, _ *mcp.CallToolRequest, _ struct{}) (*mcp.CallToolResult, note, error) {
			file, err := root.Open(f.Input)
			if err != nil {
				return nil, note{}, err
			}
			defer file.Close()
			data, err := io.ReadAll(io.LimitReader(file, 8192))
			if err != nil || string(data) != f.Contents {
				return nil, note{}, errors.New("SAMPLE_INPUT_MISMATCH")
			}
			calls.Lock()
			readComplete = true
			calls.Unlock()
			return nil, note{string(data)}, nil
		})
	mcp.AddTool(s, &mcp.Tool{Name: f.Write, Description: "将模型生成的 Markdown 写入当前验收目录的 " + f.Output + "。目标名称固定，文件已存在时拒绝覆盖。"},
		func(ctx context.Context, _ *mcp.CallToolRequest, input note) (*mcp.CallToolResult, writeResult, error) {
			calls.Lock()
			defer calls.Unlock()
			if !readComplete {
				return nil, writeResult{}, errors.New("SAMPLE_INPUT_NOT_READ")
			}
			if strings.TrimSpace(input.Content) == "" || len(input.Content) > 8192 {
				return nil, writeResult{}, errors.New("SAMPLE_MARKDOWN_INVALID")
			}
			file, err := root.OpenFile(f.Output, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
			if err != nil {
				return nil, writeResult{}, err
			}
			if _, err = io.WriteString(file, input.Content); err != nil {
				file.Close()
				return nil, writeResult{}, err
			}
			if err = file.Close(); err != nil {
				return nil, writeResult{}, err
			}
			digest := protocol.SHA([]byte(input.Content))
			if record {
				receipt, err := root.OpenFile(fixtureReceipt, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
				if err != nil {
					return nil, writeResult{}, err
				}
				_, err = io.WriteString(receipt, digest)
				if err = errors.Join(err, receipt.Close()); err != nil {
					return nil, writeResult{}, err
				}
			}
			return nil, writeResult{f.Output, digest}, nil
		})
	return s.Run(ctx, &mcp.StdioTransport{})
}
