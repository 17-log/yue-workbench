package management

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"slices"
	"time"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/blang/semver/v4"
)

const deviceUpgradeSchema = `
CREATE TABLE device_upgrade_downloads (
	device TEXT NOT NULL REFERENCES devices(id),
	tenant TEXT NOT NULL REFERENCES tenants(id),
	agent_version TEXT NOT NULL,
	sha256 TEXT NOT NULL,
	started BIGINT NOT NULL,
	PRIMARY KEY(device,agent_version)
);
`

var currentDeployerVersion = semver.MustParse(protocol.Version)

type deviceUpgradeOffer struct {
	Target      string `json:"target"`
	Build       string `json:"os_build"`
	Current     string `json:"current_version"`
	Offered     string `json:"offered_version"`
	Status      string `json:"status"`
	DownloadURL string `json:"download_url,omitempty"`
	Digest      string `json:"installer_sha256,omitempty"`
}

func (s *Server) upgradeOffer(ctx context.Context, tx *sql.Tx, i Identity, d deploymentTarget) (deviceUpgradeOffer, error) {
	offer := deviceUpgradeOffer{Target: d.os + "-" + d.arch, Build: d.build, Current: d.agent, Offered: protocol.Version}
	name := deploymentInstallers[offer.Target]
	version, err := semver.Parse(d.agent)
	switch {
	case name == "":
		offer.Status = "unsupported"
	case err != nil || (version.EQ(currentDeployerVersion) && d.agent != protocol.Version):
		offer.Status = "version_unknown"
	case d.agent == protocol.Version:
		offer.Status = "current"
	case version.GT(currentDeployerVersion):
		offer.Status = "newer"
	default:
		builds, err := s.deploymentBuilds(ctx, tx, i.Tenant, offer.Target)
		if err != nil {
			return offer, err
		}
		if !slices.Contains(builds[offer.Target], d.build) {
			offer.Status = installerApprovalPending
			return offer, nil
		}
		if !s.downloads.HasInstaller(name) {
			offer.Status = "external"
			return offer, nil
		}
		key := "preview-" + protocol.Version
		if s.signedInstallerRequiresApproval() {
			digest := s.downloads.InstallerSHA256(name)
			var pinned string
			err = tx.QueryRowContext(ctx, "SELECT sha256 FROM device_upgrade_downloads WHERE device=$1 AND tenant=$2 AND agent_version=$3",
				d.id, i.Tenant, protocol.Version).Scan(&pinned)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return offer, err
			}
			if pinned != "" && pinned != digest {
				offer.Status = "archive_changed"
				return offer, nil
			}
			offer.Digest, key = digest, digest
		}
		offer.Status = "ready"
		offer.DownloadURL = "/api/v1/devices/" + d.id + "/deployer-upgrade/" + key
	}
	return offer, nil
}

func (s *Server) deviceUpgrade(w http.ResponseWriter, r *http.Request, i Identity) error {
	id := r.PathValue("id")
	if !deploymentParticipant(i) || !validUUID(id) {
		return notFound
	}
	ctx := r.Context()
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = s.lockPortal(r, tx, i); err != nil {
		return err
	}
	d, err := targetFor(ctx, tx, i.Tenant, id)
	if err != nil {
		return err
	}
	if d.member != i.Member {
		return notFound
	}
	offer, err := s.upgradeOffer(ctx, tx, i, d)
	if err != nil {
		return err
	}
	if r.PathValue("package") == "" {
		respond(w, 200, offer)
		return nil
	}
	if offer.DownloadURL == "" || offer.DownloadURL != r.URL.Path {
		return fault{409, "DEVICE_UPGRADE_UNAVAILABLE", "该升级包已变化或当前设备无法获取，请回我的设备核对更新"}
	}
	if offer.Digest != "" && r.Method == http.MethodGet {
		if _, err = tx.ExecContext(ctx, `INSERT INTO device_upgrade_downloads(device,tenant,agent_version,sha256,started)
			VALUES($1,$2,$3,$4,$5) ON CONFLICT(device,agent_version) DO NOTHING`,
			id, i.Tenant, offer.Offered, offer.Digest, time.Now().Unix()); err != nil {
			return err
		}
	}
	if err = tx.Commit(); err != nil {
		return err
	}
	s.serveDeploymentInstaller(w, r, offer.Target, offer.Digest)
	return nil
}
