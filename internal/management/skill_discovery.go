package management

import (
	"context"
	"database/sql"
	"net/http"
	"time"

	"github.com/17-log/yue-workbench/protocol"
)

const manualSkillDiscoverySchema = `
CREATE TABLE manual_skill_discovery (
	device TEXT NOT NULL REFERENCES devices(id),skill TEXT NOT NULL REFERENCES skills(id),
	version TEXT NOT NULL REFERENCES skill_versions(id),digest TEXT NOT NULL,
	member TEXT NOT NULL REFERENCES members(id),environment TEXT NOT NULL,
	client TEXT NOT NULL,deployer TEXT NOT NULL,config_digest TEXT NOT NULL,confirmed_at TEXT NOT NULL,
	PRIMARY KEY(device,skill)
);
`

const discoveryEnvironment = `d.os||'/'||d.arch||'/'||d.build`

const discoveryBasisMatches = `e.device=o.device AND e.skill=o.skill AND e.version=o.observed_version AND e.digest=o.digest
	AND e.member=d.member AND e.client=d.client AND e.deployer=d.agent AND e.environment=` + discoveryEnvironment + `
	AND e.config_digest=d.observed_config_digest`

const discoveryCurrent = `o.present=1 AND o.host_discovered='unknown' AND d.revoked=0
	AND d.client<>'' AND d.observed_config_digest<>'' AND m.active=1 AND v.state='published' AND s.archived=0`

const discoveryCanConfirm = discoveryCurrent + ` AND d.expires>$4`

const discoveryInventory = ` FROM device_inventory_skills o JOIN devices d ON d.id=o.device
	JOIN members m ON m.id=d.member AND m.tenant=d.tenant
	JOIN skills s ON s.id=o.skill AND s.tenant=d.tenant
	JOIN skill_versions v ON v.id=o.observed_version AND v.skill=s.id`

var manualDiscoveryUnavailable = fault{409, "MANUAL_DISCOVERY_UNAVAILABLE", "请同步当前设备。只有已安装且自动发现待验证的版本可以人工确认。"}

func pruneSkillDiscovery(ctx context.Context, tx *sql.Tx, device string, now int64) error {
	_, err := tx.ExecContext(ctx, `DELETE FROM manual_skill_discovery AS e WHERE e.device=$1 AND NOT EXISTS (
		SELECT 1`+discoveryInventory+` WHERE `+discoveryBasisMatches+` AND `+discoveryCurrent+` AND d.expires>$2 AND `+visibleToDepartment("m.department")+`
	)`, device, now)
	return err
}

func (s *Server) confirmSkillDiscovery(w http.ResponseWriter, r *http.Request, i Identity) error {
	device, skill := r.PathValue("id"), r.PathValue("skill")
	var q struct {
		Version   string `json:"skill_version_id"`
		Digest    string `json:"observed_digest"`
		Witnessed bool   `json:"witnessed"`
	}
	if err := decode(w, r, &q); err != nil {
		return err
	}
	if !validUUID(device) || !validUUID(skill) || !validUUID(q.Version) || !protocol.IsSHA256(q.Digest) || !q.Witnessed {
		return invalid
	}
	ctx := r.Context()
	return s.mutate(w, r, i, q, func(tx *sql.Tx) (any, error) {
		var version, digest, environment, client, agent, config, confirmed string
		var canConfirm bool
		now := time.Now()
		err := tx.QueryRowContext(ctx, `SELECT o.observed_version,o.digest,`+discoveryEnvironment+`,d.client,d.agent,d.observed_config_digest,
			`+discoveryCanConfirm+`,COALESCE(e.confirmed_at,'')`+discoveryInventory+`
			LEFT JOIN manual_skill_discovery e ON `+discoveryBasisMatches+`
			WHERE o.device=$1 AND d.tenant=$2 AND d.member=$3 AND o.skill=$5 AND `+visibleToDepartment("m.department"),
			device, i.Tenant, i.Member, now.Unix(), skill).
			Scan(&version, &digest, &environment, &client, &agent, &config, &canConfirm, &confirmed)
		if err != nil {
			return nil, err
		}
		if version != q.Version || digest != q.Digest {
			return nil, conflict
		}
		if !canConfirm {
			return nil, manualDiscoveryUnavailable
		}
		var auditErr error
		if confirmed == "" {
			confirmed = protocol.WireTime(now)
			if _, err = tx.ExecContext(ctx, `INSERT INTO manual_skill_discovery(device,skill,version,digest,member,environment,client,deployer,config_digest,confirmed_at)
				VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10) ON CONFLICT(device,skill) DO UPDATE SET
				version=excluded.version,digest=excluded.digest,member=excluded.member,environment=excluded.environment,
				client=excluded.client,deployer=excluded.deployer,config_digest=excluded.config_digest,confirmed_at=excluded.confirmed_at`,
				device, skill, version, digest, i.Member, environment, client, agent, config, confirmed); err != nil {
				return nil, err
			}
			auditErr = auditMutation(tx, w, i, "skill.discovery.confirm", "device", device, "员工在 Codex 中核对技能已显示",
				auditField("skill_id", "", skill), auditField("skill_version_id", "", version),
				auditField("evidence_type", "", "manual_evidence"), auditField("verified_at", "", confirmed))
		}
		return map[string]string{"evidence_type": "manual_evidence", "verified_at": confirmed, "evidence_member_id": i.Member}, auditErr
	})
}
