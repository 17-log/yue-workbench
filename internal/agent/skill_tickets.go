package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"

	"github.com/17-log/yue-workbench/internal/skillpack"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

type signedSkill struct {
	manifest, signature, archive []byte
}

func (a *Agent) downloadSkill(ctx context.Context, t protocol.Task, token string) (signedSkill, error) {
	var ticket protocol.DownloadTicket
	var out signedSkill
	path := "/api/v1/skill-versions/" + t.Skill + "/download-ticket?generation=" + strconv.Itoa(t.Generation)
	_, err := a.call(ctx, "POST", path, token, map[string]string{
		"purpose": "install", "device_id": t.Device, "task_id": t.ID,
	}, &ticket)
	if err != nil {
		return out, err
	}
	id, err := uuid.Parse(ticket.ID)
	if err != nil || id.String() != ticket.ID || ticket.Artifact != t.Skill || ticket.Digest != t.Digest || !ticket.Expiry.After(time.Now()) {
		return out, errors.New("SKILL_TICKET_INVALID")
	}
	base := a.State.Portal + "/skill-download/" + ticket.ID
	if ticket.Archive != base+"/archive" || ticket.Manifest != base+"/manifest" || ticket.Signature != base+"/signature" {
		return out, errors.New("SKILL_TICKET_INVALID")
	}
	for _, part := range []struct {
		url   string
		limit int64
		dst   *[]byte
	}{
		{ticket.Manifest, 1 << 20, &out.manifest},
		{ticket.Signature, 64 << 10, &out.signature},
		{ticket.Archive, skillpack.MaxArchive, &out.archive},
	} {
		raw, err := a.readSkillPart(ctx, part.url, token, part.limit)
		if err != nil {
			return out, err
		}
		*part.dst = raw
	}
	return out, nil
}

func (a *Agent) readSkillPart(ctx context.Context, url, token string, limit int64) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := a.Client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("SKILL_DOWNLOAD_HTTP_%d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit || len(data) == 0 {
		return nil, errors.New("SKILL_SIZE_INVALID")
	}
	return data, nil
}
