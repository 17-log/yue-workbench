package management

import (
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/17-log/yue-workbench/internal/signing"
	"github.com/17-log/yue-workbench/protocol"
)

const signingSchema = `CREATE TABLE IF NOT EXISTS signing_trust (
	singleton INTEGER PRIMARY KEY CHECK(singleton=1), sequence INTEGER NOT NULL, digest TEXT NOT NULL
);`

type SigningConfig struct {
	Required     bool
	Root         string
	BundleFile   string
	DemoSeedFile string
	Transit      signing.TransitConfig
}

var signingUnavailable = fault{503, "SIGNING_UNAVAILABLE", "企业签名暂时不可用，请联系发布管理员"}

func (s *Server) configureSigning(ctx context.Context) error {
	cfg := s.Config.Signing
	if cfg.Root == "" && cfg.BundleFile == "" {
		if cfg.Required || cfg.DemoSeedFile != "" || cfg.Transit != (signing.TransitConfig{}) {
			return errors.New("management requires a pinned trust root and signed trust bundle")
		}
		if s.Config.SelfHosted {
			return s.configureSelfHostedSigning(ctx)
		}
		var current int64
		err := s.DB.QueryRowContext(ctx, "SELECT sequence FROM signing_trust WHERE singleton=1").Scan(&current)
		if !errors.Is(err, sql.ErrNoRows) {
			if err != nil {
				return err
			}
			return errors.New("database already requires signed trust")
		}
		key, err := loadKey(s.Config.DataDir)
		if err != nil {
			return err
		}
		s.signer = protocol.LocalSigner(key)
		return nil
	}
	root, err := protocol.DecodePublicKey(cfg.Root)
	if err != nil {
		return err
	}
	raw, err := signing.ReadFile(cfg.BundleFile, protocol.MaxTrustBundle)
	if err != nil {
		return fmt.Errorf("read signing trust bundle: %w", err)
	}
	if err = json.Unmarshal(raw, &s.trustBundle); err != nil {
		return protocol.ErrTrust
	}
	trust, err := s.trustBundle.Verify(root, s.Config.PublicURL, time.Now())
	if err != nil {
		return err
	}
	if s.Config.Demo && cfg.DemoSeedFile != "" && cfg.Transit == (signing.TransitConfig{}) && !cfg.Required {
		seed, err := signing.ReadFile(cfg.DemoSeedFile, ed25519.SeedSize)
		if err != nil || len(seed) != ed25519.SeedSize {
			return errors.New("invalid explicitly provisioned demo Ed25519 seed")
		}
		s.signer = protocol.LocalSigner(ed25519.NewKeyFromSeed(seed))
		if !s.signer.PublicKey().Equal(trust.ActiveKey) {
			return errors.New("demo signer differs from the active key in the trust bundle")
		}
	} else {
		if cfg.DemoSeedFile != "" {
			return errors.New("local signing seeds are only available in a demo")
		}
		s.signer, err = signing.OpenTransit(ctx, cfg.Transit, trust.ActiveKey, nil)
		if err != nil {
			return err
		}
	}
	s.trust = trust
	return nil
}

func (s *Server) configureSelfHostedSigning(ctx context.Context) error {
	rootSeed, err := loadSecret(s.Config.DataDir, "selfhosted-root.ed25519", ed25519.SeedSize)
	if err != nil {
		return err
	}
	signSeed, err := loadSecret(s.Config.DataDir, "selfhosted-signing.ed25519", ed25519.SeedSize)
	if err != nil {
		return err
	}
	rootKey := ed25519.NewKeyFromSeed(rootSeed)
	signKey := ed25519.NewKeyFromSeed(signSeed)
	rootPub := rootKey.Public().(ed25519.PublicKey)
	signPub := signKey.Public().(ed25519.PublicKey)
	s.signer = protocol.LocalSigner(signKey)
	s.selfHostedRoot = base64.StdEncoding.EncodeToString(rootPub)

	now := time.Now()
	bundlePath := filepath.Join(s.Config.DataDir, "selfhosted-trust-bundle.json")
	var currentSeq int64
	if err := s.DB.QueryRowContext(ctx, "SELECT sequence FROM signing_trust WHERE singleton=1").Scan(&currentSeq); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	// Reuse existing valid self-hosted bundle when origin, active key, and expiry still match.
	if raw, readErr := os.ReadFile(bundlePath); readErr == nil {
		var existing protocol.TrustBundle
		if json.Unmarshal(raw, &existing) == nil {
			if trust, verifyErr := existing.Verify(rootPub, s.Config.PublicURL, now); verifyErr == nil &&
				trust.ActiveKey.Equal(signPub) && trust.Sequence >= currentSeq &&
				trust.Expires > now.Add(30*24*time.Hour).Unix() {
				s.trustBundle = existing
				s.trust = trust
				return nil
			}
		}
	}
	nextSeq := max(currentSeq+1, 1)
	manifest := protocol.TrustManifest{
		Schema:    1,
		Origin:    s.Config.PublicURL,
		Sequence:  nextSeq,
		NotBefore: now.Add(-5 * time.Minute).Unix(),
		Expires:   now.Add(2 * 365 * 24 * time.Hour).Unix(),
		Active:    base64.StdEncoding.EncodeToString(signPub),
		Previous:  []string{},
	}
	bundle, err := protocol.SignTrust(manifest, rootKey)
	if err != nil {
		// Pure LAN HTTP origins (opt-in) cannot use HTTPS TrustManifest; fall back to local signer when no trust row exists.
		if s.Config.AllowLANHTTP && currentSeq == 0 {
			s.selfHostedRoot = ""
			return nil
		}
		return err
	}
	trust, err := bundle.Verify(rootPub, s.Config.PublicURL, now)
	if err != nil {
		return err
	}
	if encoded, err := json.MarshalIndent(bundle, "", "  "); err == nil {
		_ = os.WriteFile(bundlePath, encoded, 0600)
	}
	s.trustBundle = bundle
	s.trust = trust
	return nil
}

func (s *Server) activateTrust(ctx context.Context) error {
	if s.trust.Sequence == 0 {
		return nil
	}
	result, err := s.DB.ExecContext(ctx, `INSERT INTO signing_trust(singleton,sequence,digest) VALUES(1,$1,$2)
		ON CONFLICT(singleton) DO UPDATE SET sequence=excluded.sequence,digest=excluded.digest
		WHERE signing_trust.sequence<excluded.sequence OR (signing_trust.sequence=excluded.sequence AND signing_trust.digest=excluded.digest)`,
		s.trust.Sequence, s.trust.Digest)
	if err != nil {
		return err
	}
	count, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if count != 1 {
		return errors.New("signing trust rollback or sequence reuse")
	}
	return nil
}

func (s *Server) activeSigner(ctx context.Context, db queryer) (protocol.MessageSigner, error) {
	var sequence int64
	var digest string
	err := db.QueryRowContext(ctx, "SELECT sequence,digest FROM signing_trust WHERE singleton=1").Scan(&sequence, &digest)
	if s.trust.Sequence == 0 && errors.Is(err, sql.ErrNoRows) {
		return s.signer, nil
	}
	if err != nil || sequence != s.trust.Sequence || digest != s.trust.Digest || !s.trust.Current(time.Now()) {
		return nil, signingUnavailable
	}
	return s.signer, nil
}

func (s *Server) signURL(message []byte) []byte {
	mac := hmac.New(sha256.New, s.urlKey)
	mac.Write(message)
	return mac.Sum(nil)
}

func (s *Server) verifyURL(message, signature []byte) bool {
	return hmac.Equal(s.signURL(message), signature)
}
