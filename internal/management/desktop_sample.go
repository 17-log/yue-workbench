package management

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/17-log/yue-workbench/protocol"
)

const desktopSampleSchema = `
CREATE TABLE desktop_sample_runs (
	device TEXT PRIMARY KEY REFERENCES devices(id),
	tenant TEXT NOT NULL,
	run TEXT NOT NULL,
	expires INTEGER NOT NULL
);
`

var desktopSampleUnavailable = fault{403, "DESKTOP_SAMPLE_UNAVAILABLE", "请在当前设备重新准备桌面验收样例"}

func (s *Server) registerDesktopSample(w http.ResponseWriter, r *http.Request, i Identity) error {
	run := r.PathValue("run")
	if !validUUID(run) {
		return notFound
	}
	if i.TenantStatus != "active" {
		return tenantUnavailable(i.TenantStatus)
	}
	now := time.Now()
	tx, err := s.DB.BeginTx(r.Context(), nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s.lockDevice(r, tx, i); err != nil {
		return err
	}
	var finished bool
	if err = tx.QueryRowContext(r.Context(), `SELECT EXISTS(SELECT 1 FROM desktop_sample_evidence
		WHERE tenant=$1 AND device=$2 AND run=$3)`, i.Tenant, i.Device, run).Scan(&finished); err != nil {
		return err
	}
	if finished {
		return fault{409, "DESKTOP_SAMPLE_SEALED", "该样例已提交，请准备新的样例"}
	}
	_, err = tx.ExecContext(r.Context(), `INSERT INTO desktop_sample_runs(device,tenant,run,expires)
		VALUES($1,$2,$3,$4) ON CONFLICT(device) DO UPDATE SET run=excluded.run,expires=excluded.expires,sealed=0
		WHERE desktop_sample_runs.run<>excluded.run`,
		i.Device, i.Tenant, run, now.Add(protocol.DesktopSampleLifetime).Unix())
	if err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	w.WriteHeader(http.StatusNoContent)
	return nil
}

func activeDesktopSample(ctx context.Context, tx *sql.Tx, i Identity, run string) error {
	var exists int
	err := tx.QueryRowContext(ctx, `SELECT 1 FROM desktop_sample_runs
		WHERE tenant=$1 AND device=$2 AND run=$3 AND expires>$4 AND sealed=0`,
		i.Tenant, i.Device, run, time.Now().Unix()).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return desktopSampleUnavailable
	}
	return err
}

// Desktop Codex keeps the original user message in the Responses input while
// returning the sample tools. Project configuration stays limited to MCP.
func desktopSampleInput(input json.RawMessage) string {
	if !bytes.Contains(input, []byte(protocol.DesktopSamplePrefix)) {
		return ""
	}
	type content struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	var messages []struct {
		Role    string          `json:"role"`
		Type    string          `json:"type"`
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(input, &messages); err != nil {
		return ""
	}
	for index := len(messages) - 1; index >= 0; index-- {
		message := messages[index]
		if message.Role != "user" || (message.Type != "" && message.Type != "message") {
			continue
		}
		var parts []content
		if err := json.Unmarshal(message.Content, &parts); err != nil {
			var plain string
			if json.Unmarshal(message.Content, &plain) != nil {
				return ""
			}
			parts = []content{{Type: "input_text", Text: plain}}
		}
		if len(parts) == 1 && parts[0].Type == "input_text" && injectedMeetingSkill(parts[0].Text) {
			continue
		}
		for _, part := range parts {
			if part.Type != "input_text" {
				continue
			}
			for line := range strings.SplitSeq(part.Text, "\n") {
				if run, ok := strings.CutPrefix(strings.TrimSpace(line), protocol.DesktopSamplePrefix); ok && validUUID(run) {
					return run
				}
			}
		}
		return ""
	}
	return ""
}

func injectedMeetingSkill(text string) bool {
	text = strings.TrimSpace(text)
	// Codex 0.172 appends selected skill instructions as a user fragment.
	body, open := strings.CutPrefix(text, "<skill>")
	body, named := strings.CutPrefix(strings.TrimSpace(body), "<name>"+protocol.MeetingSkillSlug+"</name>")
	return open && named && strings.HasPrefix(strings.TrimSpace(body), "<path>") && strings.HasSuffix(text, "</skill>")
}
