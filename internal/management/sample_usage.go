package management

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"

	"github.com/17-log/yue-workbench/internal/ledger"
	"github.com/17-log/yue-workbench/protocol"
)

const sampleUsageSchema = ledger.SampleUsageSchema + `
ALTER TABLE devices ADD COLUMN observed_sample_run TEXT NOT NULL DEFAULT '';
`

func sampleRunHeader(r *http.Request) (string, bool) {
	return optionalUUIDHeader(r, protocol.SampleRunHeader)
}

func optionalUUIDHeader(r *http.Request, name string) (string, bool) {
	values := r.Header.Values(name)
	if len(values) == 0 {
		return "", true
	}
	if len(values) != 1 || !validUUID(values[0]) {
		return "", false
	}
	return values[0], true
}

var sampleSkillDenied = fault{403, "SAMPLE_SKILL_UNAVAILABLE", "此技能版本没有可运行的批准样例"}

func approvedSampleSkill(ctx context.Context, db queryer, i Identity, version, onlySlug string) error {
	var slug, semver string
	var system bool
	var raw []byte
	err := db.QueryRowContext(ctx, `SELECT s.slug,v.version,v.manifest,m.role='system' FROM skills s JOIN skill_versions v ON v.skill=s.id
		JOIN members m ON m.id=v.author AND m.tenant=s.tenant
		WHERE s.tenant=$1 AND v.id=$2 AND v.state='published' AND s.archived=0 AND `+visibleDepartment(3),
		i.Tenant, version, i.Department).Scan(&slug, &semver, &raw, &system)
	if errors.Is(err, sql.ErrNoRows) {
		return sampleSkillDenied
	}
	if err != nil {
		return err
	}
	var manifest struct {
		Smoke *string `json:"smoke_test_id"`
	}
	if json.Unmarshal(raw, &manifest) != nil || (onlySlug != "" && slug != onlySlug) ||
		(!protocol.MeetingSmoke(slug, manifest.Smoke) && !documentSmokeApproved(slug, semver, manifest.Smoke, system)) {
		return sampleSkillDenied
	}
	return nil
}

func documentSmokeApproved(slug, version string, smoke *string, system bool) bool {
	// Existing system-authored archives keep their original manifests and signatures.
	return protocol.DocumentDigestSmoke(slug, smoke) || (slug == protocol.DocumentDigestSkillSlug && smoke == nil && version == "1.0.0" && system)
}

type sampleSettlement struct {
	protocol.SampleUsage
	Price string `json:"-"`
}

func sampleUsage(ctx context.Context, db queryer, tenant, device, run string) (sampleSettlement, error) {
	return filteredSampleUsage(ctx, db, tenant, device, run, false)
}

func filteredSampleUsage(ctx context.Context, db queryer, tenant, device, run string, desktopOnly bool) (sampleSettlement, error) {
	summary := sampleSettlement{SampleUsage: protocol.SampleUsage{Run: run, Charge: "0"}}
	if run == "" {
		return summary, nil
	}
	var charge int64
	err := db.QueryRowContext(ctx, `SELECT COUNT(*),
		COUNT(CASE WHEN state='settled' AND amount IS NOT NULL THEN 1 END),
		COALESCE(SUM(CASE WHEN state='settled' THEN amount ELSE 0 END),0),
		COALESCE(CASE WHEN MIN(route)=MAX(route) THEN MIN(route) END,''),
		COALESCE(CASE WHEN MIN(price_id)=MAX(price_id) THEN MIN(price_id) END,'')
		FROM usage_requests WHERE tenant=$1 AND device=$2 AND sample_run=$3 AND sample_run<>'' AND (NOT $4 OR desktop_sample=1)`,
		tenant, device, run, desktopOnly).Scan(&summary.Count, &summary.Settled, &charge, &summary.Model, &summary.Price)
	summary.Charge = strconv.FormatInt(charge, 10)
	return summary, err
}

func (s *Server) sampleUsageReceipt(w http.ResponseWriter, r *http.Request, i Identity) error {
	return s.filteredSampleReceipt(w, r, i, false)
}

func (s *Server) desktopSampleUsageReceipt(w http.ResponseWriter, r *http.Request, i Identity) error {
	return s.filteredSampleReceipt(w, r, i, true)
}

func (s *Server) filteredSampleReceipt(w http.ResponseWriter, r *http.Request, i Identity, desktopOnly bool) error {
	run := r.PathValue("run")
	if !validUUID(run) {
		return notFound
	}
	summary, err := filteredSampleUsage(r.Context(), s.DB, i.Tenant, i.Device, run, desktopOnly)
	if err != nil {
		return err
	}
	if summary.Count == 0 {
		return notFound
	}
	if desktopOnly {
		summary.Model = ""
	}
	respond(w, 200, summary.SampleUsage)
	return nil
}

func (s *Server) observedSampleUsage(w http.ResponseWriter, r *http.Request, i Identity) error {
	device := r.PathValue("id")
	var run string
	err := s.DB.QueryRowContext(r.Context(), `SELECT observed_sample_run FROM devices
		WHERE id=$1 AND tenant=$2 AND (member=$3 OR $4)`, device, i.Tenant, i.Member, i.Admin()).Scan(&run)
	if err != nil {
		return err
	}
	summary, err := sampleUsage(r.Context(), s.DB, i.Tenant, device, run)
	if err != nil {
		return err
	}
	if summary.Count == 0 {
		respond(w, 200, nil)
		return nil
	}
	respond(w, 200, summary.SampleUsage)
	return nil
}
