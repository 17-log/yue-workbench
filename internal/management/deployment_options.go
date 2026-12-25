package management

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"

	"github.com/17-log/yue-workbench/protocol"
)

type deploymentOption struct {
	Target       string   `json:"target"`
	Builds       []string `json:"approved_builds"`
	Installer    string   `json:"installer"`
	RuntimeBytes int64    `json:"runtime_size_bytes"`
}

const installerApprovalPending = "approval_pending"

func (s *Server) deploymentInstaller(target string, approved bool) string {
	if !s.downloads.HasInstaller(deploymentInstallers[target]) {
		return "external"
	}
	if s.signedInstallerRequiresApproval() && !approved {
		return installerApprovalPending
	}
	return s.downloads.Format()
}

func (s *Server) signedInstallerRequiresApproval() bool {
	return !s.Config.Demo && s.downloads.Format() == "signed"
}

func (s *Server) deploymentAttemptInstaller(ctx context.Context, tx *sql.Tx, tenant, target string) (string, error) {
	approved := !s.signedInstallerRequiresApproval()
	if !approved {
		builds, err := s.deploymentBuilds(ctx, tx, tenant, target)
		if err != nil {
			return "", err
		}
		approved = len(builds[target]) != 0
	}
	return s.deploymentInstaller(target, approved), nil
}

func (s *Server) deploymentOptions(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !deploymentParticipant(i) {
		return denied
	}
	ctx := r.Context()
	tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer tx.Rollback()
	builds, err := s.deploymentBuilds(ctx, tx, i.Tenant, "")
	if err != nil {
		return err
	}
	items := make([]deploymentOption, 0, len(deploymentInstallers))
	for _, target := range []string{"windows-x64", "macos-arm64", "macos-x64"} {
		osName, arch, _ := strings.Cut(target, "-")
		pin, _ := protocol.RuntimeFor(osName, arch)
		o := deploymentOption{Target: target, Builds: builds[target], Installer: s.deploymentInstaller(target, len(builds[target]) != 0),
			RuntimeBytes: pin.Size}
		if o.Builds == nil {
			o.Builds = []string{}
		}
		items = append(items, o)
	}
	respond(w, 200, map[string]any{"items": items})
	return nil
}

func (s *Server) deploymentBuilds(ctx context.Context, tx *sql.Tx, tenant, onlyTarget string) (map[string][]string, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id,manifest FROM releases WHERE tenant=$1 AND state='approved'`, tenant)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var candidates []string
	for rows.Next() {
		var id string
		var raw []byte
		var m protocol.ReleaseManifest
		if err := rows.Scan(&id, &raw); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, err
		}
		if slices.ContainsFunc(m.Spec.Support, func(target protocol.OSSupport) bool {
			return s.deploymentTargetMatches(m, target, onlyTarget)
		}) {
			candidates = append(candidates, id)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	builds := make(map[string][]string)
	for _, id := range candidates {
		release, err := s.releaseReady(ctx, tx, tenant, id)
		if errors.Is(err, releaseUnavailable) || errors.Is(err, sql.ErrNoRows) {
			continue
		}
		if err != nil {
			return nil, err
		}
		for _, scope := range release.manifest.Spec.Support {
			if s.deploymentTargetMatches(release.manifest, scope, onlyTarget) {
				target := scope.OS + "-" + scope.Arch
				builds[target] = append(builds[target], scope.Builds...)
			}
		}
	}
	for target, list := range builds {
		slices.Sort(list)
		builds[target] = slices.Compact(list)
	}
	return builds, nil
}

func (s *Server) deploymentTargetMatches(m protocol.ReleaseManifest, support protocol.OSSupport, onlyTarget string) bool {
	target := support.OS + "-" + support.Arch
	if deploymentInstallers[target] == "" || (onlyTarget != "" && onlyTarget != target) {
		return false
	}
	a := m.DeployerFor(support.OS, support.Arch)
	return a.Version == protocol.Version &&
		(s.Config.Demo || s.downloads.Format() != "signed" || s.downloads.MatchesInstaller(support.OS, support.Arch, a.SHA256, a.Size))
}
