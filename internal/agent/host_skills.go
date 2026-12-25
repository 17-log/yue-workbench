package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/17-log/yue-workbench/protocol"
)

type hostSkill struct {
	Name, Path, Scope string
	Enabled           *bool
}

type hostSkillList struct {
	CWD    string
	Skills []hostSkill
	Errors []json.RawMessage
}

var errHostSkillDiscovery = errors.New("SKILL_DISCOVERY_UNAVAILABLE")

// The caller verifies the bundled runtime before starting the local stdio
// session. This session queries metadata without starting a model turn.
func (a *Agent) hostSkills(ctx context.Context, workspace string) (hostSkillList, error) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	process := a.codexCommand(ctx, workspace, "", "app-server", "--listen", "stdio://")
	in, err := process.StdinPipe()
	if err != nil {
		return hostSkillList{}, err
	}
	defer in.Close()
	out, err := process.StdoutPipe()
	if err != nil {
		return hostSkillList{}, err
	}
	if err = process.Start(); err != nil {
		return hostSkillList{}, err
	}
	defer func() {
		_ = in.Close()
		cancel()
		_ = process.Wait()
	}()
	reader := bufio.NewScanner(out)
	reader.Buffer(make([]byte, 16<<10), 2<<20)
	writer := json.NewEncoder(in)
	if err = writer.Encode(map[string]any{"id": 1, "method": "initialize", "params": map[string]any{
		"clientInfo": map[string]any{"name": "yue_workbench", "title": "YUE Workbench", "version": protocol.Version},
	}}); err != nil {
		return hostSkillList{}, err
	}
	var init struct{ UserAgent string }
	if err = readHostResult(reader, 1, &init); err != nil || init.UserAgent == "" {
		return hostSkillList{}, errHostSkillDiscovery
	}
	if err = writer.Encode(map[string]any{"method": "initialized"}); err != nil {
		return hostSkillList{}, err
	}
	if err = writer.Encode(map[string]any{"id": 2, "method": "skills/list", "params": map[string]any{
		"cwds": []string{workspace}, "forceReload": true,
	}}); err != nil {
		return hostSkillList{}, err
	}
	var response struct{ Data []hostSkillList }
	if err = readHostResult(reader, 2, &response); err != nil || len(response.Data) != 1 ||
		!sameSkillPath(response.Data[0].CWD, workspace) || response.Data[0].Skills == nil || response.Data[0].Errors == nil {
		return hostSkillList{}, errHostSkillDiscovery
	}
	return response.Data[0], nil
}

func readHostResult(reader *bufio.Scanner, id int, value any) error {
	for reader.Scan() {
		var reply struct {
			ID     json.RawMessage
			Error  *struct{ Code int }
			Result json.RawMessage
		}
		if json.Unmarshal(reader.Bytes(), &reply) != nil {
			return errHostSkillDiscovery
		}
		if len(reply.ID) == 0 {
			continue
		}
		var observed int
		if json.Unmarshal(reply.ID, &observed) != nil || observed != id || reply.Error != nil ||
			len(reply.Result) == 0 || json.Unmarshal(reply.Result, value) != nil {
			return errHostSkillDiscovery
		}
		return nil
	}
	return errHostSkillDiscovery
}

func sameSkillPath(reported, expected string) bool {
	if runtime.GOOS == "windows" {
		reported, expected = strings.TrimPrefix(reported, `\\?\`), strings.TrimPrefix(expected, `\\?\`)
	}
	if !filepath.IsAbs(reported) {
		return false
	}
	relative, err := filepath.Rel(expected, reported)
	return err == nil && relative == "."
}

func (h hostSkillList) discovered(slug, path string) string {
	if h.Skills == nil {
		return "unknown"
	}
	for _, m := range h.Skills {
		if m.Name == slug && (m.Scope == "repo" || m.Scope == "user") && sameSkillPath(m.Path, path) {
			if m.Enabled == nil {
				return "unknown"
			}
			if *m.Enabled {
				return "yes"
			}
			return "no"
		}
	}
	if len(h.Errors) != 0 {
		return "unknown"
	}
	return "no"
}
