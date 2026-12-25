package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

type sampleProof struct {
	Run, Digest, Config, Model string
	SkillVersion, SkillDigest  string
	Environment, Release       string
}

type localSkillSample struct {
	Path       string
	Proof      sampleProof
	VerifiedAt string
}

var errSampleUsage = errors.New(protocol.SampleUsagePending + ": 样例已通过本地检查，模型用量尚待核对")
var errSampleStale = errors.New("SAMPLE_PROOF_STALE: 样例期间运行环境、配置或产物已变化，请重新核对")

func sampleEnvironment() string {
	osName, build := platform()
	return osName + "/" + runtime.GOARCH + "/" + build + "/" + protocol.Version
}

func (a *Agent) sampleConfigDigest() string {
	data, err := atomRead(filepath.Join(a.codexHome(), "config.toml"))
	if err != nil || len(data) == 0 {
		return ""
	}
	return protocol.SHA(data)
}

func (a *Agent) currentSample(config string) bool {
	return a.currentSkillSample(meetingFixture, a.State.Sample, a.State.LastSample, config)
}

func (a *Agent) currentSkillSample(f sampleFixture, sample sampleProof, path, config string) bool {
	id, err := uuid.Parse(sample.Run)
	if err != nil || id.String() != sample.Run || config == "" || config != sample.Config ||
		sample.Environment != sampleEnvironment() || sample.Release != a.State.Release ||
		!protocol.IsSHA256(sample.Digest) || filepath.Base(path) != f.Output {
		return false
	}
	if sample.SkillVersion != "" {
		record, err := a.foundRecord(f.Slug)
		if err != nil || record == nil || record.ID != sample.SkillVersion || record.Manifest.Digest != sample.SkillDigest ||
			record.Manifest.Tenant != a.State.Tenant || checkDir(a.installedDir(f.Slug), record) != nil {
			return false
		}
	}
	dir := filepath.Dir(path)
	return filepath.Dir(dir) == filepath.Join(a.workspace(), "validation") &&
		strings.HasPrefix(filepath.Base(dir), "sample-") && f.checkOutput(dir, sample.Digest) == nil
}

func (a *Agent) VerifyDocumentDigest(ctx context.Context, requested string) error {
	if a.State.Device == "" {
		return errors.New("DEVICE_NOT_BOUND: 请先连接工作台")
	}
	token, err := a.deviceToken()
	if err != nil {
		return err
	}
	sample := a.State.DocumentSample
	if sample == nil || sample.VerifiedAt != "" || !a.currentSkillSample(documentFixture, sample.Proof, sample.Path, a.sampleConfigDigest()) {
		model, err := a.sampleModel(ctx, documentFixture, requested, true)
		if err != nil {
			return err
		}
		fmt.Fprintf(a.Output, "资料摘要样例使用企业模型 %s。\n", model)
		var result protocol.Validation
		var evidence protocol.ValidationLayers
		prepared, err := a.runSkillSample(ctx, documentFixture, uuid.NewString(), model, &result, &evidence)
		if err != nil {
			return err
		}
		if !a.currentSkillSample(documentFixture, prepared.Proof, prepared.Path, a.sampleConfigDigest()) {
			return errSampleStale
		}
		a.State.DocumentSample, sample = &prepared, &prepared
		if err := a.save(); err != nil {
			return err
		}
	}
	fmt.Fprintln(a.Output, "资料摘要样例产物", sample.Path)
	if !a.confirmDocumentUsage(ctx, token, sample) {
		return errSampleUsage
	}
	return a.save()
}

func (a *Agent) confirmDocumentUsage(ctx context.Context, token string, sample *localSkillSample) bool {
	usage, err := a.readSampleUsage(ctx, token, sample.Proof.Run)
	if err != nil || !usage.Ready() || usage.Count < 3 || usage.Model != sample.Proof.Model {
		return false
	}
	sample.VerifiedAt = protocol.WireTime(time.Now())
	fmt.Fprintf(a.Output, "资料摘要样例用量已核对 · %d 笔 · %s 微元\n", usage.Count, usage.Charge)
	return true
}

func (a *Agent) sampleUsagePending() bool {
	evidence := a.State.Verification.Business
	return evidence.Status == "blocked" && evidence.Error != nil && *evidence.Error == protocol.SampleUsagePending
}

func (a *Agent) readSampleUsage(ctx context.Context, deviceToken, run string) (protocol.SampleUsage, error) {
	return a.readGatewaySampleUsage(ctx, deviceToken, run, "/sample-runs/")
}

func (a *Agent) readGatewaySampleUsage(ctx context.Context, deviceToken, run, collection string) (protocol.SampleUsage, error) {
	var usage protocol.SampleUsage
	gateway, err := a.configuredGateway()
	if err != nil || gateway != a.State.ApprovedGateway {
		return usage, errSampleUsage
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, gateway+collection+run+"/usage", nil)
	if err != nil {
		return usage, errSampleUsage
	}
	req.Header.Set("Authorization", "Bearer "+deviceToken)
	resp, err := a.Client.Do(req)
	if err != nil {
		return usage, errSampleUsage
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK ||
		json.NewDecoder(io.LimitReader(resp.Body, 2048)).Decode(&usage) != nil || !usage.Valid(run) {
		return protocol.SampleUsage{}, errSampleUsage
	}
	return usage, nil
}

func (a *Agent) confirmSampleUsage(ctx context.Context, deviceToken string) bool {
	usage, err := a.readSampleUsage(ctx, deviceToken, a.State.Sample.Run)
	if err != nil || !usage.Ready() || (a.State.Sample.Model != "" && usage.Model != a.State.Sample.Model) {
		a.State.Result.Business = "blocked"
		a.State.Verification.Business = observedLayer("blocked", protocol.SampleUsagePending)
		return false
	}
	a.State.Result.Business = "passed"
	a.State.Verification.Business = observedLayer("passed", "")
	fmt.Fprintf(a.Output, "样例用量已核对 · %d 笔 · %s 微元\n", usage.Count, usage.Charge)
	return true
}
