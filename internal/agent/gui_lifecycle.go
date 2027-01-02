package agent

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/17-log/yue-workbench/protocol"
)

const guiStateFilename = "gui-state.json"

// GUIState is private to the current OS user. Never include it in diagnostics.
type GUIState struct {
	PID       int    `json:"pid"`
	URL       string `json:"url"`
	Origin    string `json:"origin"`
	Token     string `json:"token"`
	BridgeURL string `json:"bridge_url"`
	StartedAt string `json:"started_at"`
}

func (s GUIState) launchURL(tab string) string {
	link := s.Origin + "/?token=" + url.QueryEscape(s.Token)
	if tab != "" {
		link += "&tab=" + url.QueryEscape(tab)
	}
	return link
}

func removeGUIState(path, token string) {
	var current GUIState
	if readJSON(path, &current) == nil && current.Token == token {
		_ = os.Remove(path)
	}
}

func validGUIOrigin(origin string) bool {
	u, err := parseStrictOrigin(origin)
	return err == nil && u.Scheme == "http" && isAllowedBridgeHost(u.Host)
}

// GUI requests never use system proxies or follow redirects with the token.
var localGUIClient = &http.Client{
	Transport:     &http.Transport{DisableKeepAlives: true},
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	Timeout:       2 * time.Minute,
}

func (s GUIState) request(ctx context.Context, method, path string, body io.Reader) (*http.Response, error) {
	if !validGUIOrigin(s.Origin) || s.Token == "" {
		return nil, errors.New("GUI_STATE_INVALID")
	}
	req, err := http.NewRequestWithContext(ctx, method, s.Origin+path, body)
	if err != nil {
		return nil, err
	}
	req.Header.Set("X-YUE-GUI-Token", s.Token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return localGUIClient.Do(req)
}

func CheckRunningGUI(ctx context.Context, dir string) (*GUIState, bool) {
	absolute, _, err := stateDirectory(dir)
	if err != nil {
		return nil, false
	}
	var s GUIState
	if readJSON(filepath.Join(absolute, guiStateFilename), &s) != nil || !validGUIOrigin(s.Origin) || s.Token == "" {
		return nil, false
	}
	probe, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	resp, err := s.request(probe, http.MethodGet, "/api/state", nil)
	if err != nil {
		return nil, false
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, false
	}
	// Only the validated origin can receive the token, even with a stale URL.
	s.URL = s.launchURL("")
	if !validGUIOrigin(s.BridgeURL) {
		s.BridgeURL = ""
	}
	return &s, true
}

type URIActionNotice struct {
	Action  string   `json:"action"`
	Status  string   `json:"status"`
	Slug    string   `json:"slug,omitempty"`
	Name    string   `json:"name,omitempty"`
	Version string   `json:"version,omitempty"`
	Targets []string `json:"targets,omitempty"`
	Message string   `json:"message"`
	Error   string   `json:"error,omitempty"`
}

var openURIWindow = openBrowser

type YUEURI struct {
	Action    string
	Tab       string
	Slug      string
	VersionID string
	Targets   []string
}

func ParseYUEURI(raw string) (YUEURI, error) {
	invalid := errors.New("YUE_URI_INVALID: 无效的工作台链接")
	u, err := url.Parse(raw)
	if err != nil || !strings.EqualFold(u.Scheme, "yue") || u.User != nil || (u.Path != "" && u.Path != "/") || u.Fragment != "" {
		return YUEURI{}, invalid
	}
	q, err := url.ParseQuery(u.RawQuery)
	if err != nil {
		return YUEURI{}, invalid
	}
	link := YUEURI{Action: strings.ToLower(u.Host)}
	switch link.Action {
	case "open":
		link.Tab = q.Get("tab")
		switch link.Tab {
		case "", "clients", "skills", "diag":
		default:
			return YUEURI{}, invalid
		}
	case "install-skill":
		link.Tab = "skills"
		link.Slug = strings.TrimSpace(q.Get("slug"))
		link.VersionID = strings.TrimSpace(q.Get("version_id"))
		if (link.Slug == "" && link.VersionID == "") || (link.Slug != "" && (!skillSlug.MatchString(link.Slug) || len(link.Slug) > 64)) ||
			len(link.VersionID) > 256 || strings.ContainsAny(link.VersionID, "/\\\r\n\x00") {
			return YUEURI{}, invalid
		}
		for _, group := range q["targets"] {
			for _, id := range strings.Split(group, ",") {
				id = normalizeClientID(id)
				if id == "" {
					continue
				}
				if id != "all" && !slices.Contains(allDirectSkillTargetIDs, id) {
					return YUEURI{}, invalid
				}
				if !slices.Contains(link.Targets, id) {
					link.Targets = append(link.Targets, id)
				}
			}
		}
	default:
		return YUEURI{}, invalid
	}
	return link, nil
}

func (link YUEURI) forward(ctx context.Context, s *GUIState, noBrowser bool) error {
	if link.Action == "install-skill" {
		data, _ := json.Marshal(map[string]any{
			"skill_id": cmp.Or(link.VersionID, link.Slug), "version_id": link.VersionID, "slug": link.Slug, "targets": link.Targets,
		})
		resp, err := s.request(ctx, http.MethodPost, "/api/direct/skills/install", bytes.NewReader(data))
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			if resp.StatusCode == http.StatusUnauthorized && !noBrowser && os.Getenv("YUE_AGENT_NO_BROWSER") != "1" {
				_ = openURIWindow(s.launchURL(""))
			}
			return fmt.Errorf("技能安装失败 (HTTP %d)", resp.StatusCode)
		}
	}
	if !noBrowser && os.Getenv("YUE_AGENT_NO_BROWSER") != "1" {
		return openURIWindow(s.launchURL(link.Tab))
	}
	return nil
}

// HandleYUEURI is also the single-instance entry point for normal GUI launches.
func HandleYUEURI(ctx context.Context, dir, raw string, noBrowser, allowHTTP bool, out io.Writer) error {
	link, err := ParseYUEURI(raw)
	if err != nil {
		return err
	}
	if s, ok := CheckRunningGUI(ctx, dir); ok {
		return link.forward(ctx, s, noBrowser)
	}
	a, err := Open(dir, out)
	if errors.Is(err, ErrAgentBusy) {
		if noBrowser && link.Action == "open" {
			return nil
		}
		// A concurrent launch may still be publishing its state file.
		wait, cancel := context.WithTimeout(ctx, 3*time.Second)
		defer cancel()
		for {
			select {
			case <-wait.Done():
				if link.Action == "open" && ctx.Err() == nil {
					fmt.Fprintln(out, "本地助手正在启动或忙碌，请稍后重新打开。")
					return nil
				}
				return err
			case <-time.After(100 * time.Millisecond):
				if s, ok := CheckRunningGUI(wait, dir); ok {
					return link.forward(ctx, s, noBrowser)
				}
			}
		}
	}
	if err != nil {
		return err
	}
	defer a.Close()
	a.NoBrowser, a.AllowHTTPDefault = noBrowser, allowHTTP
	a.opener = openURIWindow
	if link.Action == "open" {
		if link.Tab == "" {
			return a.ServeGUI(ctx)
		}
		return a.serveGUI(ctx, link.Tab)
	}
	headless := noBrowser || os.Getenv("YUE_AGENT_NO_BROWSER") == "1"
	notice := &URIActionNotice{Action: link.Action, Slug: link.Slug, Targets: link.Targets}
	if !headless && !a.HasDirectSession() {
		notice.Status = "login_required"
		notice.Message = "请先登录企业工作台后再安装技能"
		return a.serveGUIWithAction(ctx, "clients", notice)
	}
	res, installErr := a.DirectInstallSkill(ctx, cmp.Or(link.VersionID, link.Slug), link.Targets)
	notice.Slug = cmp.Or(res.Slug, link.Slug)
	notice.Name, notice.Version = res.Name, res.Version
	switch {
	case len(res.Conflicts) > 0 || errors.Is(installErr, errSkillConflict) || (installErr != nil && strings.HasPrefix(installErr.Error(), "SKILL_LOCAL_CONFLICT")):
		notice.Status = "conflict"
		notice.Message = "已保留技能 " + notice.Slug + " 的本地修改，请在技能中心处理冲突。"
	case installErr != nil:
		notice.Status = "error"
		notice.Error = installErr.Error()
		notice.Message = "技能安装失败，请检查登录状态和网络连接后重试。"
	default:
		notice.Status = "installed"
		notice.Targets = res.Targets
		notice.Message = fmt.Sprintf("已安装技能 %s (%s)", res.Name, res.Version)
	}
	fmt.Fprintln(out, notice.Message)
	if headless {
		return installErr
	}
	return a.serveGUIWithAction(ctx, "skills", notice)
}

type Diagnostics struct {
	Version         string                   `json:"version"`
	GatewayProbe    DirectGatewayProbeResult `json:"gateway_probe"`
	Clients         []ClientSyncStatus       `json:"clients"`
	Connectors      []LocalConnectorStatus   `json:"connectors"`
	GUIRunning      bool                     `json:"gui_running"`
	Bridge          BridgeStatus             `json:"bridge"`
	PrecheckSummary string                   `json:"precheck_summary"`
}

func (a *Agent) Diagnostics(ctx context.Context) (Diagnostics, error) {
	overview, err := a.InspectMultiClient(ctx)
	if err != nil {
		return Diagnostics{}, err
	}
	g := LocalGUI{agent: a}
	s, running := CheckRunningGUI(ctx, a.Dir)
	bridge := g.bridgeStatusSnapshot()
	if running && s.BridgeURL != "" {
		bridge = BridgeStatus{Enabled: true, Listening: true, URL: s.BridgeURL, Addr: strings.TrimPrefix(s.BridgeURL, "http://")}
	}
	return Diagnostics{Version: protocol.ProductVersion, GatewayProbe: a.DirectProbeGateway(ctx), Clients: overview.Clients,
		Connectors: g.probeLocalConnectors(ctx), GUIRunning: running, Bridge: bridge, PrecheckSummary: a.Precheck(ctx).Summary()}, nil
}
