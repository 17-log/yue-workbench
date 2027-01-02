package agent

import (
	"context"
	"errors"
	"net/http"
	"os/exec"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

type officeJob struct {
	State         string `json:"state"`
	StepText      string `json:"step_text"`
	Hint          string `json:"hint"`
	Done          bool   `json:"done"`
	ManualCommand string `json:"manual_command,omitempty"`
	DownloadURL   string `json:"download_url,omitempty"`
}

type officeSetup struct {
	mu                        sync.Mutex
	jobs                      map[string]officeJob
	latest                    map[string]string
	lookPath                  func(string) (string, error)
	run                       func(context.Context, bool, string, ...string) (string, error)
	pollInterval, authTimeout time.Duration
	read                      officeRead
}

// Bound retained output even when npm retries or logs large diagnostics.
type officeLogTail []byte

const officeLogLimit = 4096

func (tail *officeLogTail) Write(p []byte) (int, error) {
	n := len(p)
	if n >= officeLogLimit {
		*tail = append((*tail)[:0], p[n-officeLogLimit:]...)
	} else {
		if overflow := len(*tail) + n - officeLogLimit; overflow > 0 {
			*tail = append((*tail)[:0], (*tail)[overflow:]...)
		}
		*tail = append(*tail, p...)
	}
	return n, nil
}

func runOfficeCommand(ctx context.Context, login bool, name string, args ...string) (string, error) {
	cmd, err := officeCommand(ctx, name, args...)
	if err != nil {
		return "", err
	}
	if login {
		// Only DingTalk launches its own browser. Its output must never become
		// part of a GUI response. The caller owns the authorization timeout.
		if err := cmd.Start(); err != nil {
			return "", err
		}
		go func() { _ = cmd.Wait() }()
		return "", nil
	}
	var log officeLogTail
	cmd.Stdout, cmd.Stderr = &log, &log
	cmd.WaitDelay = 2 * time.Second
	err = cmd.Run()
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	return string(log), err
}

func (g *LocalGUI) handleOfficeSetup(w http.ResponseWriter, r *http.Request) {
	s := &g.agent.office
	if r.Method == http.MethodGet {
		s.mu.Lock()
		job, ok := s.jobs[r.URL.Query().Get("job")]
		s.mu.Unlock()
		if !ok {
			writeGUIError(w, 404, "未找到安装任务")
			return
		}
		writeGUIJSON(w, 200, job)
		return
	}
	var in struct {
		Preset string `json:"preset"`
	}
	if !readGUIRequest(w, r, &in) {
		return
	}
	in.Preset = strings.ToLower(strings.TrimSpace(in.Preset))
	c, ok := officeDefaults[in.Preset]
	if !ok {
		writeGUIError(w, 400, "请选择支持的办公工具")
		return
	}
	s.mu.Lock()
	if s.jobs == nil {
		s.jobs = make(map[string]officeJob)
		s.latest = make(map[string]string)
	}
	id := s.latest[in.Preset]
	if id == "" || s.jobs[id].Done {
		delete(s.jobs, id)
		id = uuid.NewString()
		s.latest[in.Preset] = id
		s.jobs[id] = officeJob{State: "checking", StepText: "正在检查办公工具"}
		go g.runOfficeSetup(id, c)
	}
	s.mu.Unlock()
	writeGUIJSON(w, 202, map[string]string{"job_id": id})
}

func (g *LocalGUI) runOfficeSetup(id string, c LocalConnectorStatus) {
	s := &g.agent.office
	look, run := s.lookPath, s.run
	if look == nil {
		look = exec.LookPath
	}
	if run == nil {
		run = runOfficeCommand
	}
	update := func(state, text, hint, manual string) {
		s.mu.Lock()
		defer s.mu.Unlock()
		j := s.jobs[id]
		j.State, j.StepText, j.Hint = state, text, hint
		j.Done = state == "need_node" || state == "failed" || state == "done" || state == "manual"
		if state == "need_node" {
			j.DownloadURL = "https://nodejs.org/zh-cn/download"
		}
		j.ManualCommand = manual
		s.jobs[id] = j
	}
	if _, err := look(c.Command); err != nil {
		if _, err := look("npm"); err != nil {
			update("need_node", "需要先安装一个小组件（Node.js）", "安装后请重新打开本地助手，再试一次。", "")
			return
		}
		if c.Package == "" {
			update("failed", "办公工具安装失败", "缺少安装包名称。", "")
			return
		}
		update("installing", "正在安装办公工具", "", "")
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		log, err := run(ctx, false, "npm", "install", "-g", c.Package)
		cancel()
		if err != nil {
			log += "\n" + err.Error()
			hint := "请检查网络连接后重试。"
			if strings.Contains(log, "EACCES") {
				hint = "安装目录没有写入权限，请联系管理员调整权限后重试。"
			}
			if errors.Is(err, context.DeadlineExceeded) {
				hint = "安装超时，请检查网络后重试。"
			}
			update("failed", "办公工具安装失败", hint, "")
			return
		}
	}
	// Ignore even a previously populated token directory. Only a positive
	// status response can finish setup, and ambiguous state never starts login.
	interval, timeout := s.pollInterval, s.authTimeout
	if interval <= 0 {
		interval = 2 * time.Second
	}
	if timeout <= 0 {
		timeout = 3 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	status := checkOfficeStatus(ctx, c.Preset, s.read)
	if status.AuthReady {
		update("done", "本机工具报告已授权", "", "")
		return
	}
	if status.AuthState == "unsupported_version" {
		update("manual", "请更新企业微信 CLI", "完成后重新检测。", c.InstallHint)
		return
	}
	if c.Preset == "feishu_cli" {
		if status.AuthState == "needs_setup" || status.AuthState == "unknown" {
			update("manual", "请先检查飞书应用配置", "只有首次使用且未配置时才运行第一条命令。请在终端核对授权范围。", "lark-cli config init\nlark-cli auth login")
		} else {
			update("manual", "请在终端核对飞书授权范围", "如需登录，请执行下方命令。", c.AuthCommand)
		}
		return
	}
	if status.AuthState != "signed_out" {
		_, detail := status.display()
		update("failed", "授权尚未确认", detail, "")
		return
	}
	if c.Preset == "wecom_cli" {
		// Keep the QR and authorization URL in the user's interactive terminal.
		update("manual", "请在终端打开企微授权二维码", "请本人扫码，成功后返回这里检查。", "wecom-cli auth init --noninteractive")
		return
	}
	if c.Preset != "dingtalk_cli" {
		update("failed", "不支持该工具", "", "")
		return
	}
	update("authorizing", "请在浏览器中完成钉钉授权", "", "")
	if _, err := run(ctx, true, "dws", "auth", "login"); err != nil {
		update("failed", "无法启动授权", "请在终端完成 dws auth login 后重试。", "")
		return
	}
	tick := time.NewTicker(interval)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			update("failed", "授权等待超时", "请确认浏览器已完成登录，再试一次。", "")
			return
		case <-tick.C:
			if checkOfficeStatus(ctx, c.Preset, s.read).AuthReady {
				update("done", "本机工具报告已授权", "", "")
				return
			}
		}
	}
}
