package management

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/17-log/yue-workbench/protocol"
)

const deviceDirectorySchema = `
CREATE INDEX devices_by_tenant_id ON devices(tenant,id);
CREATE INDEX devices_by_member_id ON devices(tenant,member,id);
`

const deviceRecordColumns = `d.id,d.member,d.alias,d.os,d.arch,d.build,d.agent,d.client,d.heartbeat,d.revoked,d.expires,
	d.validation,d.heartbeat_evidence,d.release_verified_at`

const deviceOnlineSeconds = 180

type deviceRecord struct {
	id, member, alias, os, arch, build, agent, client, validation, evidence string
	lastSeen, expires, releaseVerified                                      int64
	revoked                                                                 bool
}

func readDeviceRecord(row interface{ Scan(...any) error }, other ...any) (deviceRecord, error) {
	var d deviceRecord
	fields := []any{&d.id, &d.member, &d.alias, &d.os, &d.arch, &d.build, &d.agent, &d.client, &d.lastSeen, &d.revoked,
		&d.expires, &d.validation, &d.evidence, &d.releaseVerified}
	err := row.Scan(append(fields, other...)...)
	return d, err
}

func (d deviceRecord) active(now int64) bool {
	return !d.revoked && d.expires > now
}

func (d deviceRecord) online(now int64) bool {
	return d.active(now) && d.lastSeen > now-deviceOnlineSeconds
}

func (d deviceRecord) version(now int64) int {
	if d.active(now) {
		return 1
	}
	return 2
}

func deviceTime(unix int64) any {
	if unix > 0 {
		return at(unix)
	}
	return nil
}

func (d deviceRecord) contract(now int64) (map[string]any, error) {
	var validation any = json.RawMessage(d.evidence)
	if d.evidence == "" {
		var checks protocol.Validation
		if err := json.Unmarshal([]byte(d.validation), &checks); err != nil {
			return nil, err
		}
		layers := (protocol.ValidationLayers{}).WithStatuses(checks)
		for _, layer := range []*protocol.ValidationLayer{&layers.Installation, &layers.Launch, &layers.ToolChain, &layers.Business} {
			if layer.Status == "passed" || layer.Status == "failed" {
				layer.Evidence = "automatic"
			}
			if layer.Status == "passed" && d.releaseVerified != 0 {
				stamp := at(d.releaseVerified)
				layer.VerifiedAt = &stamp
			}
		}
		validation = layers
	}

	state := "active"
	if !d.active(now) {
		state = "revoked"
	}
	return map[string]any{
		"id": d.id, "member_id": d.member, "alias": d.alias, "os": d.os, "os_build": d.build, "arch": d.arch,
		"agent_version": d.agent, "client_version": nullable(d.client), "status": state, "online": d.online(now),
		"last_seen_at": deviceTime(d.lastSeen), "version": d.version(now), "validation": validation,
	}, nil
}

type deviceDirectoryFilter struct {
	Tenant, Actor, Role, Member, Online, Query, Scope string
	ActiveOnly, Legacy                                bool
}

var deviceSearchEscape = strings.NewReplacer("!", "!!", "%", "!%", "_", "!_")

func (s *Server) listDevices(w http.ResponseWriter, r *http.Request, i Identity) error {
	values := r.URL.Query()
	legacy := r.Header.Get("Accept") == protocol.LegacyDeviceMediaType
	filter := deviceDirectoryFilter{
		Tenant: i.Tenant, Actor: i.Member, Role: i.Role,
		Member: values.Get("member_id"), Online: values.Get("online"), Query: strings.TrimSpace(values.Get("q")),
		Scope: values.Get("scope"), ActiveOnly: values.Get("active") == "true", Legacy: legacy,
	}
	if (filter.Member != "" && !validUUID(filter.Member)) ||
		(filter.Online != "" && filter.Online != "true" && filter.Online != "false") ||
		(filter.Scope != "" && filter.Scope != "me") || (values.Has("active") && !filter.ActiveOnly) || (filter.Query != "" && !bounded(filter.Query, 120)) {
		return invalid
	}
	limit := 20
	if legacy {
		limit = 100
	}
	if value := values.Get("limit"); value != "" {
		var err error
		limit, err = strconv.Atoi(value)
		if err != nil || limit < 1 || limit > 100 {
			return invalid
		}
	}

	var after string
	if cursor := values.Get("cursor"); cursor != "" {
		if err := s.readPageCursor("device-page", filter, cursor, &after); err != nil || !validUUID(after) {
			return invalid
		}
	}
	now := time.Now().Unix()
	canListOthers := filter.Scope != "me" && (i.Admin() || i.ReleaseOperator())
	fields, joins := "", ""
	if legacy {
		fields = `,m.name,d.desired_release,d.applied_release,d.observed_release,
			COALESCE(desired.version,''),COALESCE(applied.version,''),
			CASE WHEN e.id IS NULL THEN '' WHEN ` + desktopEvidenceCurrent + ` THEN e.state ELSE 'stale' END,COALESCE(e.desktop_version,'')`
		joins = `LEFT JOIN releases desired ON desired.tenant=d.tenant AND desired.id=d.desired_release
			LEFT JOIN releases applied ON applied.tenant=d.tenant AND applied.id=d.applied_release
			LEFT JOIN desktop_sample_evidence e ON e.device=d.id AND e.tenant=d.tenant AND ` + latestDesktopEvidence
	}
	online := `(d.revoked=0 AND d.expires>$2 AND d.heartbeat>$7)`
	rows, err := s.DB.QueryContext(r.Context(), `SELECT `+deviceRecordColumns+fields+`
		FROM devices d JOIN members m ON m.id=d.member AND m.tenant=d.tenant `+joins+`
		WHERE d.tenant=$1 AND (d.member=$3 OR $4) AND ($5='' OR d.member=$5)
		AND ($6='' OR `+online+`=($6='true')) AND (NOT $12 OR (d.revoked=0 AND d.expires>$2))
		AND ($8='' OR d.id=$8 OR LOWER(d.alias) LIKE '%' || LOWER($9) || '%' ESCAPE '!'
			OR LOWER(m.name) LIKE '%' || LOWER($9) || '%' ESCAPE '!'
			OR EXISTS (SELECT 1 FROM membership_identities mi JOIN users u ON u.id=mi.user_id
				WHERE mi.tenant=m.tenant AND mi.member=m.id AND LOWER(u.email) LIKE '%' || LOWER($9) || '%' ESCAPE '!'))
		AND d.id>$10 ORDER BY d.id LIMIT $11`,
		i.Tenant, now, i.Member, canListOthers, filter.Member, filter.Online, now-deviceOnlineSeconds,
		filter.Query, deviceSearchEscape.Replace(filter.Query), after, limit+1, filter.ActiveOnly)
	if err != nil {
		return err
	}
	defer rows.Close()
	items := make([]map[string]any, 0, limit)
	var next any
	var last string
	for rows.Next() {
		if len(items) == limit {
			next = s.pageCursor("device-page", filter, last)
			break
		}
		var d deviceRecord
		var item map[string]any
		if legacy {
			d, item, err = readPortalDevice(rows, i.Member, now)
		} else {
			d, err = readDeviceRecord(rows)
			if err == nil {
				item, err = d.contract(now)
			}
		}
		if err != nil {
			return err
		}
		last = d.id
		items = append(items, item)
	}
	if err = rows.Err(); err != nil {
		return err
	}
	w.Header().Add("Vary", "Accept")
	respond(w, http.StatusOK, map[string]any{"items": items, "next_cursor": next, "has_more": next != nil})
	return nil
}

func readPortalDevice(row interface{ Scan(...any) error }, actor string, now int64) (deviceRecord, map[string]any, error) {
	var name, desired, applied, observed, desiredVersion, appliedVersion, desktop, desktopVersion string
	d, err := readDeviceRecord(row, &name, &desired, &applied, &observed, &desiredVersion, &appliedVersion, &desktop, &desktopVersion)
	if err != nil {
		return d, nil, err
	}
	state := "offline"
	if !d.active(now) {
		state = "revoked"
	} else if d.online(now) {
		state = "online"
	}
	item := map[string]any{
		"device_id": d.id, "device_alias": d.alias, "os": d.os, "arch": d.arch, "os_build": d.build, "agent_version": d.agent,
		"client_version": d.client, "last_heartbeat_at": deviceTime(d.lastSeen), "status": state, "validation": json.RawMessage(d.validation),
		"member_id": d.member, "member_name": name, "desktop_evidence": desktop, "desktop_version": desktopVersion,
		"desired_release_id": desired, "applied_release_id": applied, "observed_release_id": observed,
		"desired_release_version": desiredVersion, "applied_release_version": appliedVersion, "release_verified_at": deviceTime(d.releaseVerified),
		"can_check_deployer_upgrade": d.member == actor && d.active(now),
	}
	return d, item, nil
}
