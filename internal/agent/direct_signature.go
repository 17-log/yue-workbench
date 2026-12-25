package agent

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/17-log/yue-workbench/internal/skillpack"
	"github.com/17-log/yue-workbench/protocol"
	"github.com/gowebpki/jcs"
)

var errSkillSignature = errors.New("SKILL_SIGNATURE_INVALID: 技能签名验证失败")

func signingKeys(list []string, extra ...string) []string {
	var keys []string
	for _, raw := range slices.Concat(list, extra) {
		if key := strings.TrimSpace(raw); key != "" && !slices.Contains(keys, key) {
			keys = append(keys, key)
		}
	}
	return keys
}

// Only checksum-only portals with no trust material can omit a signature.
func verifyDirectSkillSignature(session DirectSession, sk DirectRemoteSkill, header string, archive []byte, actualSHA string) error {
	header = strings.TrimSpace(header)
	envelope := bytes.TrimSpace(sk.SignatureEnvelope)
	if bytes.Equal(envelope, []byte("null")) {
		envelope = nil
	}
	if len(envelope) == 0 && strings.HasPrefix(header, "{") {
		envelope = []byte(header)
	}
	rawSig := strings.TrimSpace(sk.Ed25519Sig)
	if rawSig == "" {
		rawSig = header
	}
	encoded := signingKeys(session.SigningPublicKeysB64, session.SigningPublicKeyB64, protocol.EmbeddedTrustRoot)
	if len(encoded) == 0 {
		encoded = signingKeys(sk.catalogKeys, sk.SigningPublicKeyB64)
	}
	if len(encoded) == 0 && len(envelope) == 0 && rawSig == "" {
		return nil
	}
	if len(encoded) == 0 || (len(envelope) == 0 && rawSig == "") {
		return errSkillSignature
	}
	var keys []ed25519.PublicKey
	for _, key := range encoded {
		pk, err := protocol.DecodePublicKey(strings.TrimSpace(key))
		if err != nil {
			return errSkillSignature
		}
		keys = append(keys, pk)
	}

	manifest := bytes.TrimSpace(sk.Manifest)
	if bytes.Equal(manifest, []byte("null")) {
		manifest = nil
	}
	var m skillpack.Manifest
	if len(manifest) > 0 {
		if json.Unmarshal(manifest, &m) != nil || !strings.EqualFold(m.Digest, actualSHA) ||
			(m.Slug != "" && m.Slug != sk.Slug) || (session.Tenant.ID != "" && m.Tenant != "" && session.Tenant.ID != m.Tenant) {
			return errSkillSignature
		}
		if len(envelope) > 0 {
			tenant := session.Tenant.ID
			if tenant == "" {
				tenant = m.Tenant
			}
			if _, err := skillpack.VerifyWithKeys(manifest, envelope, archive, keys, tenant); err != nil {
				return errSkillSignature
			}
			return nil
		}
	}
	sig, err := base64.StdEncoding.DecodeString(rawSig)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return errSkillSignature
	}
	var messages [][]byte
	if len(manifest) > 0 {
		canon, err := jcs.Transform(manifest)
		if err != nil {
			return errSkillSignature
		}
		messages = [][]byte{canon}
	} else {
		digest := sha256.Sum256(archive)
		messages = [][]byte{[]byte(actualSHA), digest[:], []byte(fmt.Sprintf("yue-skill-v1:%s:%s:%s", sk.Slug, sk.Version, actualSHA)), archive}
	}
	for _, msg := range messages {
		for _, pk := range keys {
			if ed25519.Verify(pk, msg, sig) {
				return nil
			}
		}
	}
	return errSkillSignature
}
