package agent

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
)

type guiPrefs struct {
	ViewMode string `json:"view_mode"`
}

func (a *Agent) prefs() guiPrefs {
	var p guiPrefs
	if readJSON(filepath.Join(a.Dir, "gui-prefs.json"), &p) != nil || p.ViewMode != "tech" {
		p.ViewMode = "simple"
	}
	return p
}

func readGUIRequest(w http.ResponseWriter, r *http.Request, out any) bool {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 8192))
	if err != nil || json.Unmarshal(data, out) != nil {
		writeGUIError(w, 400, "请求格式无效")
		return false
	}
	return true
}

func (g *LocalGUI) handlePrefs(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		writeGUIJSON(w, 200, g.agent.prefs())
		return
	}
	var p guiPrefs
	if !readGUIRequest(w, r, &p) {
		return
	}
	if p.ViewMode != "simple" && p.ViewMode != "tech" {
		writeGUIError(w, 400, "VIEW_MODE_INVALID: 请选择简洁模式或技术排查")
		return
	}
	g.mu.Lock()
	err := writeJSON(filepath.Join(g.agent.Dir, "gui-prefs.json"), p)
	g.mu.Unlock()
	if err != nil {
		writeGUIError(w, 500, "无法保存显示偏好")
		return
	}
	writeGUIJSON(w, 200, p)
}

var guiCode = regexp.MustCompile(`^([A-Z_][A-Z_0-9]*)(?:[:：]\s*|\s+\([0-9]{3}\)\s*|$)`)
var guiNetwork = regexp.MustCompile(`(?i)无法连接|timeout|deadline exceeded|connection refused|dial tcp|no such host|network|x509|tls handshake`)
var guiChinese = regexp.MustCompile(`\p{Han}`)

func humanizeGUIError(status int, msg string) map[string]string {
	msg = strings.TrimSpace(msg)
	code := fmt.Sprintf("HTTP_%d", status)
	for first := true; ; first = false {
		m := guiCode.FindStringSubmatch(msg)
		if m == nil {
			break
		}
		if first {
			code = m[1]
		}
		msg = strings.TrimSpace(msg[len(m[0]):])
	}
	hint := "请检查填写的内容后重试，仍有问题请联系管理员。"
	switch {
	case code == "DIRECT_NOT_LOGGED_IN":
		msg, hint = "尚未登录企业工作台", "请先在本地助手中登录公司账号。"
	case code == "ALREADY_BOUND_OTHER_PORTAL":
		msg, hint = "本机已连接其他工作台", "请先退出原工作台，再连接新的工作台。"
	case strings.HasPrefix(code, "ONBOARDING_"):
		hint = "请从公司工作台重新下载并导入入职配置。"
	case guiNetwork.MatchString(msg):
		msg, hint = "暂时无法连接工作台", "请检查网络和工作台地址，必要时连接公司内网后重试。"
	case status == 401 || code == "HTTP_401":
		hint = "请重新打开本地助手并登录。"
	case status == 403 || code == "HTTP_403":
		hint = "请确认登录账号有权访问，或联系管理员开通权限。"
	case status >= 500 || strings.HasPrefix(code, "HTTP_5"):
		hint = "请稍后重试，若问题持续请联系管理员。"
	}
	if !guiChinese.MatchString(msg) {
		msg = "操作未完成"
	}
	return map[string]string{"error": msg, "code": code, "hint": hint}
}
