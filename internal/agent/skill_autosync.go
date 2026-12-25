package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/17-log/yue-workbench/protocol"
)

type DirectSkillSyncError struct {
	Slug    string `json:"slug"`
	Name    string `json:"name"`
	Target  string `json:"target"`
	Message string `json:"message"`
	Hint    string `json:"hint"`
	Detail  string `json:"detail"`
}

type DirectSkillConflict struct {
	Slug          string `json:"slug"`
	Name          string `json:"name"`
	Target        string `json:"target"`
	LocalVersion  string `json:"local_version"`
	StagedVersion string `json:"staged_version"`
	StagedAt      string `json:"staged_at"`
	Reason        string `json:"reason"`
}

func (s *DirectSkillSyncSummary) fail(slug, name, target string, err error) {
	msg, hint := "技能同步失败", "请检查网络和本机目录权限后重试。"
	if strings.Contains(err.Error(), "SHA256") || errors.Is(err, errSkillSignature) {
		msg, hint = "技能包校验失败，已停止安装", "请联系发布者检查技能包并重新发布。"
	}
	s.Failed++
	s.Errors = append(s.Errors, DirectSkillSyncError{slug, name, target, msg, hint, err.Error()})
}

func (s DirectSkillSyncSummary) CLIError() error {
	if s.Failed > 0 {
		return fmt.Errorf("有 %d 项技能同步失败", s.Failed)
	}
	return nil
}

func (s DirectSkillSyncSummary) outcome(err error) (string, string) {
	switch {
	case err != nil:
		return "error", "技能同步失败，请检查登录状态和网络"
	case s.Failed > 0:
		return "partial", fmt.Sprintf("有 %d 项技能同步失败，其余技能已检查", s.Failed)
	case len(s.Conflicts) > 0:
		return "partial", "已保留本地修改，请选择如何处理"
	case s.Installed+s.Updated+s.Pruned > 0:
		return "updated", fmt.Sprintf("已安装 %d 项，更新 %d 项，清理 %d 项", s.Installed, s.Updated, s.Pruned)
	default:
		return "unchanged", "已是最新"
	}
}

// SkillAutoSyncer belongs to an Agent. The scheduler never holds mu during
// network or disk I/O. A buffered wakeup coalesces repeated login events.
type SkillAutoSyncer struct {
	mu                      sync.Mutex
	wake                    chan struct{}
	done                    chan struct{}
	interval                time.Duration
	lastAt, result, summary string
	errors                  []DirectSkillSyncError
}

func skillSyncTiming() (time.Duration, time.Duration) {
	raw := strings.TrimSpace(os.Getenv("YUE_SKILL_SYNC_INTERVAL"))
	interval, err := time.ParseDuration(raw)
	switch {
	case strings.EqualFold(raw, "off") || (err == nil && interval == 0):
		interval = 0
	case err != nil || interval < 0:
		interval = 10 * time.Minute
	default:
		interval = max(5*time.Second, interval)
	}
	delay, err := time.ParseDuration(strings.TrimSpace(os.Getenv("YUE_SKILL_SYNC_INITIAL_DELAY")))
	if err != nil || delay < 0 {
		delay = 5 * time.Second
	}
	return interval, delay
}

func (a *Agent) StartSkillAutoSync(ctx context.Context) {
	interval, delay := skillSyncTiming()
	a.startSkillAutoSync(ctx, interval, delay)
}

func (a *Agent) startSkillAutoSync(ctx context.Context, interval, delay time.Duration) <-chan struct{} {
	s := &a.autoSync
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.wake != nil {
		return s.done
	}
	s.interval = interval
	s.done = make(chan struct{})
	if interval <= 0 {
		close(s.done)
		return s.done
	}
	s.wake = make(chan struct{}, 1)
	go func(wake <-chan struct{}, done chan struct{}) {
		defer func() { s.mu.Lock(); s.wake = nil; close(done); s.mu.Unlock() }()
		timer := time.NewTimer(delay)
		defer timer.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-wake:
			case <-timer.C:
			}
			if ctx.Err() != nil {
				return
			}
			a.autoSyncTick(ctx)
			timer.Reset(interval)
		}
	}(s.wake, s.done)
	return s.done
}

func (a *Agent) autoSyncTick(ctx context.Context) {
	defer func() {
		if recover() != nil {
			a.autoSync.record(DirectSkillSyncSummary{}, errors.New("技能同步异常"))
		}
	}()
	a.skillSyncMu.Lock()
	defer a.skillSyncMu.Unlock()
	if ctx.Err() == nil && a.HasDirectSession() {
		a.syncSkillsLocked(ctx, nil, DirectSkillSyncOptions{}, true)
	}
}

// Called with skillSyncMu held, so a previous login's catalog can never be
// used to reconcile a new session.
func (a *Agent) resetSkillSync(login bool) {
	_ = os.Remove(a.catalogFile())
	s := &a.autoSync
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastAt, s.result, s.summary, s.errors = "", "", "", nil
	if login && s.wake != nil {
		select {
		case s.wake <- struct{}{}:
		default:
		}
	}
}

func (s *SkillAutoSyncer) record(summary DirectSkillSyncSummary, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastAt = protocol.Now()
	s.result, s.summary = summary.outcome(err)
	s.errors = append([]DirectSkillSyncError{}, summary.Errors...)
	if err != nil {
		s.errors = []DirectSkillSyncError{{Message: s.summary, Hint: "请重新登录或稍后重试。", Detail: err.Error()}}
	}
}

func (a *Agent) addSyncState(out map[string]any, label func(string) string) {
	s := &a.autoSync
	s.mu.Lock()
	out["last_sync_at"], out["last_sync_result"], out["last_sync_summary"] = s.lastAt, s.result, s.summary
	errs := append([]DirectSkillSyncError{}, s.errors...)
	interval := s.interval
	if s.done == nil {
		interval, _ = skillSyncTiming()
	}
	s.mu.Unlock()
	conflicts := a.localConflicts()
	if label != nil {
		for i, e := range errs {
			errs[i].Slug, errs[i].Name, errs[i].Target = label(e.Slug), label(e.Name), label(e.Target)
			errs[i].Message, errs[i].Hint = label(e.Message), label(e.Hint)
			errs[i].Detail = ""
		}
		for i, c := range conflicts {
			conflicts[i].Slug, conflicts[i].Name = label(c.Slug), label(c.Name)
			conflicts[i].LocalVersion, conflicts[i].StagedVersion = label(c.LocalVersion), label(c.StagedVersion)
			conflicts[i].StagedAt = label(c.StagedAt)
		}
	}
	out["skill_sync_interval_sec"] = int64(interval / time.Second)
	out["sync_errors"], out["conflicts"] = errs, conflicts
}

type skillCatalog struct {
	etag                 string
	complete, singlePage bool
	PageComplete         *bool               `json:"complete,omitempty"`
	NextOffset           *int                `json:"next_offset,omitempty"`
	SigningPublicKeyB64  string              `json:"signing_public_key_b64"`
	SigningPublicKeysB64 []string            `json:"signing_public_keys_b64"`
	SigningKeyID         string              `json:"signing_key_id"`
	Skills               []DirectRemoteSkill `json:"skills"`
}

type skillCatalogCache struct {
	ETag       string              `json:"etag"`
	SinglePage bool                `json:"single_page"`
	FetchedAt  string              `json:"fetched_at"`
	Skills     []DirectRemoteSkill `json:"skills"`
}

func (a *Agent) catalogFile() string { return filepath.Join(a.Dir, "skill-catalog-cache.json") }

// Only a background reconciliation uses the validator. Listing and manual
// sync always fetch the full catalog including current signature material.
func (a *Agent) fetchSkillCatalog(ctx context.Context, session DirectSession, key string, background bool) (skillCatalog, bool, error) {
	var catalog skillCatalog
	seen := map[string]bool{}
	offset := 0
	for n := 0; n < 40; n++ {
		page, unchanged, err := a.fetchSkillPage(ctx, session, key, offset, background && n == 0)
		if err != nil || unchanged {
			return skillCatalog{}, unchanged, err
		}
		if n == 0 {
			catalog = page
			catalog.Skills = nil
		}
		for _, sk := range page.Skills {
			if sk.Slug == "" || !seen[sk.Slug] {
				catalog.Skills = append(catalog.Skills, sk)
				seen[sk.Slug] = true
			}
		}
		complete := len(page.Skills) < 500
		if page.PageComplete != nil {
			complete = *page.PageComplete
		}
		if complete {
			catalog.complete, catalog.singlePage = true, n == 0
			return catalog, false, nil
		}
		if page.NextOffset != nil && *page.NextOffset > offset {
			offset = *page.NextOffset
		} else if len(page.Skills) > 0 {
			offset += len(page.Skills)
		} else {
			return skillCatalog{}, false, errors.New("技能目录分页没有进展，已保留本地技能")
		}
	}
	return skillCatalog{}, false, cliCodeError{ExitCode: 1, Code: "SKILL_CATALOG_TOO_LARGE", Message: "企业技能目录超过分页上限", Hint: "请联系企业管理员缩减可见技能数量或稍后重试。"}
}

func (a *Agent) fetchSkillPage(ctx context.Context, session DirectSession, key string, offset int, background bool) (skillCatalog, bool, error) {
	var catalog skillCatalog
	portal, err := allowedURLWithHTTP(session.PortalURL, false, session.AllowHTTP)
	if err != nil {
		return catalog, false, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, fmt.Sprintf("%s/api/v1/client/skills?limit=500&offset=%d", portal, offset), nil)
	if err != nil {
		return catalog, false, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("X-YUE-Client-Version", clientVersion())
	req.Header.Set("Accept", "application/json")
	if background {
		var cache struct {
			ETag       string `json:"etag"`
			SinglePage bool   `json:"single_page"`
		}
		if data, err := os.ReadFile(a.catalogFile()); err == nil && json.Unmarshal(data, &cache) == nil && cache.SinglePage && cache.ETag != "" {
			req.Header.Set("If-None-Match", cache.ETag)
		}
	}
	resp, err := a.httpClient().Do(req)
	if err != nil {
		return catalog, false, fmt.Errorf("无法连接企业工作台：%w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode == 304 && req.Header.Get("If-None-Match") != "" {
		return catalog, true, nil
	}
	if resp.StatusCode != 200 {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return catalog, false, parseDirectHTTPError(resp.StatusCode, raw)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 32<<20)).Decode(&catalog); err != nil {
		return catalog, false, fmt.Errorf("技能列表解析失败：%w", err)
	}
	if catalog.Skills == nil {
		return catalog, false, errors.New("工作台未返回有效的技能列表，已保留本地技能")
	}
	catalog.etag = resp.Header.Get("ETag")
	return catalog, false, nil
}

// Publish a validator only after reconciliation, so an interrupted sync
// cannot leave an ETag that prevents retrying an unfinished installation.
func (a *Agent) saveSkillCatalog(catalog skillCatalog) {
	if catalog.complete && catalog.singlePage && catalog.etag != "" {
		data, err := json.Marshal(skillCatalogCache{ETag: catalog.etag, SinglePage: true, FetchedAt: protocol.Now(), Skills: catalog.Skills})
		if err == nil && writeAtomic0600(a.catalogFile(), data) == nil {
			return
		}
	}
	_ = os.Remove(a.catalogFile())
}
