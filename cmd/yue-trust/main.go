package main

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"

	"github.com/17-log/yue-workbench/internal/signing"
	"github.com/17-log/yue-workbench/protocol"
)

func main() {
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	seedFile := flag.String("seed-file", "", "path to the protected Ed25519 root seed")
	manifest := flag.String("manifest", "", "JSON trust or CLI release manifest to sign")
	addTo := flag.String("add-to", "", "add a second root signature to a trust bundle over this same manifest")
	args := os.Args[1:]
	if len(args) > 0 && args[0] == "sign-cli-release" {
		args = append(args[1:], args[0])
	}
	if err := flag.CommandLine.Parse(args); err != nil {
		return err
	}
	if flag.NArg() != 1 || *seedFile == "" {
		return errors.New("usage: yue-trust -seed-file PATH [-manifest PATH] [-add-to PATH] init|public|sign|sign-cli-release")
	}
	if *addTo != "" && flag.Arg(0) != "sign" {
		return errors.New("-add-to requires sign")
	}
	if flag.Arg(0) == "init" && *manifest == "" {
		pub, private, err := ed25519.GenerateKey(nil)
		if err != nil {
			return err
		}
		f, err := os.OpenFile(*seedFile, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		_, err = f.Write(private.Seed())
		if err == nil {
			err = f.Sync()
		}
		err = errors.Join(err, f.Close())
		if err != nil {
			_ = os.Remove(*seedFile)
			return err
		}
		_, err = fmt.Fprintln(os.Stdout, base64.StdEncoding.EncodeToString(pub))
		return err
	}
	raw, err := signing.ReadFile(*seedFile, ed25519.SeedSize)
	if err != nil || len(raw) != ed25519.SeedSize {
		return errors.New("invalid Ed25519 root seed file")
	}
	key := ed25519.NewKeyFromSeed(raw)
	switch flag.Arg(0) {
	case "sign-cli-release":
		return signCLIRelease(*manifest, key)
	case "public":
		_, err = fmt.Fprintln(os.Stdout, base64.StdEncoding.EncodeToString(key.Public().(ed25519.PublicKey)))
		return err
	case "sign":
		input, err := signing.ReadFile(*manifest, protocol.MaxTrustBundle/2)
		if err != nil {
			return err
		}
		var policy protocol.TrustManifest
		decoder := json.NewDecoder(bytes.NewReader(input))
		decoder.DisallowUnknownFields()
		if err = decoder.Decode(&policy); err != nil {
			return err
		}
		if decoder.Decode(new(any)) != io.EOF {
			return errors.New("expected a single trust manifest")
		}
		bundle, err := protocol.SignTrust(policy, key)
		if err != nil {
			return err
		}
		if *addTo != "" {
			raw, err := signing.ReadFile(*addTo, protocol.MaxTrustBundle)
			if err != nil {
				return err
			}
			var previous protocol.TrustBundle
			if err = json.Unmarshal(raw, &previous); err != nil {
				return err
			}
			bundle, err = previous.WithCoSignature(bundle)
			if err != nil {
				return err
			}
		}
		return json.NewEncoder(os.Stdout).Encode(bundle)
	default:
		return errors.New("expected init, public, sign or sign-cli-release")
	}
}

func signCLIRelease(path string, key ed25519.PrivateKey) error {
	const maxManifest = 64 << 10
	data, err := signing.ReadFile(path, maxManifest)
	if err != nil {
		return err
	}
	var manifest protocol.CLIReleaseManifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return err
	}
	if strings.TrimSpace(manifest.Version) == "" || strings.ContainsRune(manifest.Version, 0) || len(manifest.Assets) == 0 {
		return errors.New("CLI 发布清单缺少有效版本或文件")
	}
	dir := filepath.Dir(path)
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer root.Close()
	for i := range manifest.Assets {
		asset := &manifest.Assets[i]
		if err := hashCLIAsset(root, asset); err != nil {
			return fmt.Errorf("%q: %w", asset.File, err)
		}
		message := protocol.CLIReleaseMessage(asset.OS, asset.Arch, manifest.Version, asset.SHA256)
		asset.SignatureB64 = base64.StdEncoding.EncodeToString(ed25519.Sign(key, message))
	}
	data, err = json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if len(data) > maxManifest {
		return errors.New("签名后清单超过 64 KiB")
	}
	tmp, err := os.CreateTemp(dir, ".cli-release-*.tmp")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err = tmp.Write(data); err == nil {
		err = tmp.Sync()
	}
	if err = errors.Join(err, tmp.Close()); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		return err
	}
	_, err = os.Stdout.Write(data)
	return err
}

func hashCLIAsset(root *os.Root, asset *protocol.CLIReleaseAsset) error {
	const limit = 128 << 20
	if asset.OS != "linux" && asset.OS != "macos" && asset.OS != "windows" ||
		asset.Arch != "x64" && asset.Arch != "arm64" {
		return errors.New("无效的系统或架构")
	}
	name := asset.File
	if !filepath.IsLocal(name) || strings.TrimSpace(name) == "" || strings.ContainsAny(name, "/\\:\r\n\x00") || strings.Contains(name, "..") {
		return errors.New("无效的发布文件名")
	}
	st, err := root.Lstat(name)
	if err != nil || !st.Mode().IsRegular() || st.Size() <= 0 || st.Size() > limit {
		return errors.New("发布文件必须是非空普通文件且不超过 128 MiB")
	}
	f, err := root.Open(name)
	if err != nil {
		return err
	}
	defer f.Close()
	if opened, err := f.Stat(); err != nil || !os.SameFile(st, opened) {
		return errors.New("发布文件已被替换")
	}
	hash := sha256.New()
	size, err := io.Copy(hash, io.LimitReader(f, limit+1))
	if err != nil {
		return err
	}
	if size != st.Size() {
		return errors.New("发布文件大小已变化")
	}
	asset.Size, asset.SHA256 = size, fmt.Sprintf("%x", hash.Sum(nil))
	return nil
}
