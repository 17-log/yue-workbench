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
	State       string `json:"state"`
	StepText    string `json:"step_text"`
	Hint        string `json:"hint"`
	Done        bool   `json:"done"`
	LogTail     string `json:"log_tail"`
	DownloadURL string `json:"download_url,omitempty"`
}

type officeSetup struct {
	mu                        sync.Mutex
	jobs                      map[string]officeJob
	latest                    map[string]string
	lookPath                  func(string) (string, error)
	run                       func(context.Context, bool, string, ...string) (string, error)
	pollInterval, authTimeout time.Duration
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

func runOfficeCommand(ctx context.Context, detached bool, name string, args ...string) (string, error) {
	if detached {
		cmd := exec.Command(name, args...)
		if err := cmd.Start(); err != nil {
			return "", err
		}
		go func() { _ = cmd.Wait() }()
		return "", nil
	}
	cmd := exec.CommandContext(ctx, name, args...)
	var log officeLogTail
	cmd.Stdout, cmd.Stderr = &log, &log
	cmd.WaitDelay = 2 * time.Second
	err := cmd.Run()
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
	update := func(state, text, hint, log string) {
		s.mu.Lock()
		defer s.mu.Unlock()
		j := s.jobs[id]
		j.State, j.StepText, j.Hint = state, text, hint
		j.Done = state == "need_node" || state == "failed" || state == "done"
		if state == "need_node" {
			j.DownloadURL = "https://nodejs.org/zh-cn/download"
		}
		j.LogTail += log
		if len(j.LogTail) > officeLogLimit {
			j.LogTail = j.LogTail[len(j.LogTail)-officeLogLimit:]
		}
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
			update("failed", "办公工具安装失败", hint, log)
			return
		}
		update("authorizing", "请在浏览器中完成账号授权", "", log)
	} else {
		update("authorizing", "请在浏览器中完成账号授权", "", "")
	}
	// Only launch built-in arguments. Never execute an auth hint from the portal.
	action := "login"
	if c.Preset == "wecom_cli" {
		action = "init"
	}
	if _, err := run(context.Background(), true, c.Command, "auth", action); err != nil {
		update("failed", "无法启动授权", "请重新打开助手，确认办公工具已安装。", err.Error())
		return
	}
	interval, timeout := s.pollInterval, s.authTimeout
	if interval <= 0 {
		interval = time.Second
	}
	if timeout <= 0 {
		timeout = 3 * time.Minute
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	tick := time.NewTicker(interval)
	defer tick.Stop()
	home, _ := g.agent.userHomeDir()
	for !hasOfficeCLIAuthState(home, c) {
		select {
		case <-timer.C:
			update("failed", "授权等待超时", "请确认浏览器已完成登录，再试一次。", "")
			return
		case <-tick.C:
		}
	}
	// Connector status is probed from disk on every read, with no stale cache.
	g.inspectConnectors(context.Background(), false)
	update("done", "办公工具已接通", "", "")
}
