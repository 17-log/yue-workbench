package management

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/17-log/yue-workbench/protocol"
)

const devicePolicySchema = `
ALTER TABLE devices ADD COLUMN policy_revision INTEGER NOT NULL DEFAULT 0;
ALTER TABLE devices ADD COLUMN policy_fingerprint TEXT NOT NULL DEFAULT '';
ALTER TABLE tasks ADD COLUMN leased_policy_revision INTEGER NOT NULL DEFAULT 0;
`

func legacyDeviceRequest(r *http.Request) bool {
	accept := r.Header.Get("Accept")
	return accept == protocol.LegacyDeviceMediaType || (accept == "" && r.UserAgent() == "Go-http-client/1.1")
}

func (s *Server) policy(w http.ResponseWriter, r *http.Request, i Identity) error {
	w.Header().Add("Vary", "Accept")
	w.Header().Add("Vary", "User-Agent")
	if legacyDeviceRequest(r) {
		return s.writeDevicePolicy(w, r, i, true, true)
	}
	return s.writeDevicePolicy(w, r, i, false, false)
}

func (s *Server) runtimePolicy(w http.ResponseWriter, r *http.Request, i Identity) error {
	return s.writeDevicePolicy(w, r, i, true, false)
}

func (s *Server) writeDevicePolicy(w http.ResponseWriter, r *http.Request, i Identity, runtime, legacy bool) error {
	ctx := r.Context()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s.lockDevice(r, tx, i); err != nil {
		return err
	}
	signer, err := s.activeSigner(ctx, tx)
	if err != nil {
		return err
	}
	p, _, err := s.devicePolicy(ctx, tx, i, time.Now())
	if err != nil {
		return err
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	if !runtime {
		respond(w, http.StatusOK, p)
		return nil
	}
	key := signer.PublicKey()
	modelName := s.Config.Model
	if modelName == "" || modelName == "yue-unconfigured" {
		if registered, regErr := s.registeredModelsForTenant(ctx, s.DB, i.Tenant); regErr == nil && len(registered) > 0 {
			modelName = registered[0].Name
		} else {
			modelName = "yue-unconfigured"
		}
	}
	agent := protocol.RuntimePolicy{
		Tenant: i.Tenant, Member: i.Member, PublicKey: base64.StdEncoding.EncodeToString(key), KeyID: protocol.SigningKeyID(key),
		Gateway: s.Config.GatewayURL + "/gateway/v1", Model: modelName, Version: protocol.Codex, Demo: s.Config.Demo, SelfHosted: s.Config.SelfHosted,
	}
	if !legacy {
		agent.Revision = p.Revision
	}
	if s.trust.Sequence != 0 {
		agent.TrustBundle = &s.trustBundle
	}
	respond(w, http.StatusOK, agent)
	return nil
}

func (s *Server) devicePolicy(ctx context.Context, tx *sql.Tx, i Identity, now time.Time) (protocol.DevicePolicy, releaseRecord, error) {
	var p protocol.DevicePolicy
	var release releaseRecord
	var desired, fingerprint string
	var expires int64
	err := tx.QueryRowContext(ctx, `SELECT desired_release,expires,policy_revision,policy_fingerprint FROM devices
		WHERE id=$1 AND tenant=$2 AND member=$3`, i.Device, i.Tenant, i.Member).Scan(&desired, &expires, &p.Revision, &fingerprint)
	if err != nil {
		return p, release, err
	}
	p.Models, p.Skills = []string{}, []string{}
	lockedSkills := map[string]bool{}
	grants, err := s.readModelGrant(ctx, tx, i.Tenant, i.Member)
	if err != nil {
		return p, release, err
	}
	p.Models = grants.Effective
	if desired != "" {
		release, err = s.releaseReady(ctx, tx, i.Tenant, desired)
		if err == nil {
			target, targetErr := targetFor(ctx, tx, i.Tenant, i.Device)
			err = targetErr
			if err == nil && !approvedEnvironment(release.manifest, target.os, target.arch, target.build, target.agent) {
				err = releaseUnavailable
			}
		}
		switch {
		case errors.Is(err, sql.ErrNoRows), errors.Is(err, releaseUnavailable):
			release = releaseRecord{}
		case err != nil:
			return p, release, err
		default:
			p.Release = &release.ID
			p.Configuration = &release.manifest.Spec.ConfigArtifact
			for _, skill := range release.manifest.Skills {
				var visible string
				err := tx.QueryRowContext(ctx, `SELECT s.id FROM skill_versions v JOIN skills s ON v.skill=s.id
					WHERE v.id=$1 AND s.tenant=$2 AND s.archived=0 AND `+visibleDepartment(3)+` AND v.state='published'`,
					skill.ID, i.Tenant, i.Department).Scan(&visible)
				if err == nil {
					p.Skills = append(p.Skills, skill.ID)
					lockedSkills[visible] = true
				} else if !errors.Is(err, sql.ErrNoRows) {
					return p, release, err
				}
			}
		}
	}
	defaults, err := defaultSkillReferences(ctx, tx, i, lockedSkills)
	if err != nil {
		return p, release, err
	}
	p.Skills = append(p.Skills, defaults...)
	slices.Sort(p.Skills)
	p.Skills = slices.Compact(p.Skills)
	material, err := json.Marshal([]any{p.Release, p.Configuration, p.Models, p.Skills, s.trust.Sequence, s.trust.Digest, s.Config.GatewayURL, s.Config.Model, s.Config.Demo})
	if err != nil {
		return p, release, err
	}
	if next := protocol.SHA(material); fingerprint != next || p.Revision == 0 {
		p.Revision++
		if _, err = tx.ExecContext(ctx, "UPDATE devices SET policy_revision=$1,policy_fingerprint=$2 WHERE id=$3", p.Revision, next, i.Device); err != nil {
			return p, release, err
		}
	}
	p.ServerTime, p.AuthorizationExpiry = at(now.Unix()), at(expires)
	return p, release, nil
}
