package agent

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

type configRecovery struct {
	ID     string       `json:"id"`
	Digest string       `json:"sha256"`
	Claims configClaims `json:"claims"`
}

var errConfigInvalid = errors.New("CFG_INVALID: 企业 Codex 配置无法解析")
var errConfigRecoveryMissing = errors.New("CFG_REPAIR_SNAPSHOT_REQUIRED: 缺少可核验的企业配置快照，已保留当前文件")
var errConfigArchiveConflict = errors.New("CFG_REPAIR_ARCHIVE_CONFLICT: 无法核对已保存的损坏配置原件")

func readRegularConfig(path string) ([]byte, error) {
	info, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, errConfigPath
	}
	return atomRead(path)
}

func (a *Agent) readProfileConfig() ([]byte, error) {
	profile := a.codexHome()
	for _, dir := range []string{filepath.Dir(profile), profile} {
		if err := ensureSkillDirectory(dir, false); errors.Is(err, os.ErrNotExist) {
			return nil, nil
		} else if err != nil {
			return nil, errConfigPath
		}
	}
	return readRegularConfig(filepath.Join(profile, "config.toml"))
}

func swapConfig(path string, old, next []byte) error {
	current, err := readRegularConfig(path)
	if err != nil {
		return err
	}
	if configDigest(current) != configDigest(old) {
		return errConfigPath
	}
	if bytes.Equal(old, next) && (old == nil) == (next == nil) {
		return nil
	}
	return atomicWithPermissions(path, old, next, copyConfigPermissions)
}

func (a *Agent) configRecoveryFile(id string) string {
	return filepath.Join(a.codexHome(), "config.recovery-"+id+".toml")
}

func (a *Agent) verifiedConfigRecovery(snapshot configRecovery) []byte {
	id, err := uuid.Parse(snapshot.ID)
	if err != nil || id == uuid.Nil || id.String() != snapshot.ID || !protocol.IsSHA256(snapshot.Digest) {
		return nil
	}
	raw, err := readRegularConfig(a.configRecoveryFile(snapshot.ID))
	if err != nil || configDigest(raw) != snapshot.Digest {
		return nil
	}
	return raw
}

func (a *Agent) configRecoveryBaseline(old []byte, p Policy) ([]byte, *configRecovery, error) {
	if p.Configuration == nil || !p.ConfigPrecondition {
		return nil, nil, errConfigInvalid
	}
	if p.ExpectedConfig == nil || *p.ExpectedConfig != configDigest(old) {
		return nil, nil, errConfigPath
	}
	ownership, err := a.loadConfigOwnership(old)
	if err != nil {
		return nil, nil, err
	}
	for _, candidate := range ownership.Recovery {
		if raw := a.verifiedConfigRecovery(candidate); raw != nil {
			if _, err = decodeConfig(raw); err == nil {
				return raw, &candidate, nil
			}
		}
	}
	// Older deployments can have an exact release digest but no recovery entry.
	if protocol.IsSHA256(a.State.ReleaseConfigSHA) {
		raw, err := readRegularConfig(filepath.Join(a.codexHome(), "config.previous.toml"))
		if err == nil && configDigest(raw) == a.State.ReleaseConfigSHA {
			if _, err = decodeConfig(raw); err == nil {
				return raw, &configRecovery{Digest: a.State.ReleaseConfigSHA, Claims: ownership.Claims}, nil
			}
		}
	}
	return nil, nil, errConfigRecoveryMissing
}

func (a *Agent) stageConfigRecovery(raw []byte, claims configClaims, before []configRecovery) ([]configRecovery, error) {
	digest := configDigest(raw)
	entry := configRecovery{Digest: digest, Claims: claims}
	var older []configRecovery
	for _, snapshot := range before {
		if a.verifiedConfigRecovery(snapshot) == nil {
			continue
		}
		if snapshot.Digest == digest {
			entry.ID = snapshot.ID
		} else if len(older) == 0 {
			older = []configRecovery{snapshot}
		}
	}
	if entry.ID == "" {
		entry.ID = uuid.NewString()
		if err := atomic(a.configRecoveryFile(entry.ID), nil, raw); err != nil {
			return nil, err
		}
	}
	return append([]configRecovery{entry}, older...), nil
}

func (a *Agent) pruneConfigRecovery(before, keep []configRecovery) {
	for _, snapshot := range before {
		if slices.ContainsFunc(keep, func(entry configRecovery) bool { return snapshot.ID == entry.ID }) {
			continue
		}
		if a.verifiedConfigRecovery(snapshot) != nil {
			_ = os.Remove(a.configRecoveryFile(snapshot.ID))
		}
	}
}

func damagedConfigName(raw []byte) string { return "config.damaged-" + configDigest(raw) + ".toml" }

func (a *Agent) preserveDamagedConfig(raw []byte) error {
	path := filepath.Join(a.codexHome(), damagedConfigName(raw))
	prior, err := readRegularConfig(path)
	if err != nil {
		return err
	}
	if prior != nil {
		if !bytes.Equal(prior, raw) {
			return errConfigArchiveConflict
		}
		return nil
	}
	return atomic(path, nil, raw)
}
