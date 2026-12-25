package management

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/17-log/yue-workbench/protocol"
	"github.com/google/uuid"
)

func (s *Server) buildOnboardingProfile(r *http.Request, i Identity, attemptID string) (protocol.OnboardingProfile, error) {
	profile := protocol.OnboardingProfile{
		Schema:      protocol.OnboardingSchema,
		PortalURL:   s.Config.PublicURL,
		GatewayURL:  s.Config.GatewayURL + "/gateway/v1",
		TenantName:  i.TenantName,
		TrustRoot:   s.TrustRoot(),
		AllowHTTP:   s.Config.AllowLANHTTP,
		GeneratedAt: protocol.Now(),
	}
	if attemptID != "" {
		if !validUUID(attemptID) {
			return protocol.OnboardingProfile{}, invalid
		}
		var bound int64
		err := s.DB.QueryRowContext(r.Context(), `SELECT bound FROM deployment_attempts WHERE id=$1 AND tenant=$2 AND member=$3`,
			attemptID, i.Tenant, i.Member).Scan(&bound)
		if errors.Is(err, sql.ErrNoRows) {
			return protocol.OnboardingProfile{}, notFound
		}
		if err != nil {
			return protocol.OnboardingProfile{}, err
		}
		if bound == 0 {
			profile.DeploymentCode = s.deploymentCode(attemptID, time.Now().Unix()/86400)
		}
	}
	return profile, nil
}

func (s *Server) onboardingConfig(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !deploymentParticipant(i) {
		return denied
	}
	profile, err := s.buildOnboardingProfile(r, i, r.URL.Query().Get("attempt_id"))
	if err != nil {
		return err
	}
	token, err := profile.EncodeToken()
	if err != nil {
		return err
	}
	if r.URL.Query().Get("download") == "1" {
		raw, err := json.MarshalIndent(profile, "", "  ")
		if err != nil {
			return err
		}
		raw = append(raw, '\n')
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": "yue-onboard.json"}))
		w.WriteHeader(200)
		_, _ = w.Write(raw)
		return nil
	}
	respond(w, 200, map[string]any{
		"filename": "yue-onboard.json",
		"profile":  profile,
		"token":    token,
	})
	return nil
}

// deploymentBundle streams a signature-preserving distribution ZIP containing
// the untouched universal platform installer, a pre-filled yue-onboard.json,
// a SHA-256 manifest, and quick-start instructions.
func (s *Server) deploymentBundle(w http.ResponseWriter, r *http.Request, i Identity) error {
	if !deploymentParticipant(i) {
		return denied
	}
	target := r.PathValue("target")
	installerName := deploymentInstallers[target]
	if installerName == "" {
		return notFound
	}
	attemptID := r.URL.Query().Get("attempt_id")
	if attemptID == "" && s.Config.SelfHosted {
		_ = s.DB.QueryRowContext(r.Context(), `
			SELECT id FROM deployment_attempts
			WHERE tenant=$1 AND member=$2 AND target=$3 AND bound=0 AND canceled=0
			ORDER BY created DESC LIMIT 1`, i.Tenant, i.Member, target).Scan(&attemptID)
		if attemptID == "" {
			newAttempt := uuid.NewString()
			now := time.Now().Unix()
			if _, aErr := s.DB.ExecContext(r.Context(), `
				INSERT INTO deployment_attempts(id,tenant,member,slot,target,created,started,downloaded)
				VALUES($1,$2,$3,$4,$5,$6,$6,$6)`,
				newAttempt, i.Tenant, i.Member, uuid.NewString(), target, now); aErr == nil {
				attemptID = newAttempt
			}
		}
	}
	profile, err := s.buildOnboardingProfile(r, i, attemptID)
	if err != nil {
		return err
	}
	if s.signedInstallerRequiresApproval() {
		ctx := r.Context()
		tx, err := s.DB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return err
		}
		installerState, checkErr := s.deploymentAttemptInstaller(ctx, tx, i.Tenant, target)
		_ = tx.Rollback()
		if checkErr != nil {
			return checkErr
		}
		if installerState != "signed" && installerState != "preview" {
			return fault{404, "DEPLOYMENT_INSTALLER_NOT_APPROVED", "当前平台安装包未获企业批准或暂不可下载"}
		}
	}
	installerBytes, err := s.downloads.ReadInstaller(installerName)
	if err != nil && strings.HasPrefix(target, "linux-") {
		if candName, candBytes, ok := s.linuxDownloadCandidate(target); ok {
			installerName, installerBytes, err = candName, candBytes, nil
		} else if s.Config.SelfHosted {
			installerName = "yue-linux-quickstart.sh"
			installerBytes = []byte("#!/usr/bin/env bash\nset -euo pipefail\necho \"YUE 企业 AI 工作台 Linux 快速接入\"\necho \"模型网关: " + profile.GatewayURL + "\"\necho \"请登录工作台获取个人 API Key (yue_sk_...) 或导入同目录 yue-onboard.json\"\n")
			err = nil
		}
	}
	if err != nil {
		return fault{404, "INSTALLER_UNAVAILABLE", "服务端未找到该平台的通用安装包，请确认 dist 目录已构建"}
	}
	onboardJSON, err := json.MarshalIndent(profile, "", "  ")
	if err != nil {
		return err
	}
	onboardJSON = append(onboardJSON, '\n')
	onboardToken, err := profile.EncodeToken()
	if err != nil {
		return err
	}

	bundleName := map[string]string{
		"windows-x64": "YUE-Workbench-Windows-x64-Bundle.zip",
		"macos-arm64": "YUE-Workbench-macOS-Apple-Silicon-Bundle.zip",
		"macos-x64":   "YUE-Workbench-macOS-Intel-Bundle.zip",
		"linux-x64":   "YUE-Workbench-Linux-x64-Bundle.zip",
		"linux-arm64": "YUE-Workbench-Linux-arm64-Bundle.zip",
	}[target]
	readme := bundleReadme(target, installerName, profile, onboardToken)

	// Record funnel download timestamp if linked to a deployment attempt.
	if attemptID != "" {
		now := time.Now().Unix()
		_, _ = s.DB.ExecContext(r.Context(), `UPDATE deployment_attempts
			SET downloaded=CASE WHEN downloaded=0 THEN $1 ELSE downloaded END,
				started=CASE WHEN started=0 THEN $1 ELSE started END
			WHERE id=$2 AND tenant=$3 AND member=$4`, now, attemptID, i.Tenant, i.Member)
	}

	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": bundleName}))
	zw := zip.NewWriter(w)
	defer zw.Close()

	var checksumLines []string
	if strings.HasPrefix(target, "macos-") {
		// Copy macOS .app entries verbatim (preserving executable bits & Apple signature)
		// so employees only unzip once and see YUE Workbench.app next to yue-onboard.json.
		if copiedChecksums, err := copyZipEntries(zw, installerBytes); err == nil {
			checksumLines = append(checksumLines, copiedChecksums...)
		} else {
			// Fallback to storing raw zip untouched.
			_ = writeZipEntry(zw, installerName, installerBytes, zip.Store)
			checksumLines = append(checksumLines, fmt.Sprintf("%s  %s", protocol.SHA(installerBytes), installerName))
		}
	} else if strings.HasPrefix(target, "linux-") {
		hdr := &zip.FileHeader{Name: installerName, Method: zip.Deflate, Modified: time.Now().UTC()}
		hdr.SetMode(0755)
		if ew, err := zw.CreateHeader(hdr); err == nil {
			_, _ = ew.Write(installerBytes)
		}
		checksumLines = append(checksumLines, fmt.Sprintf("%s  %s", protocol.SHA(installerBytes), installerName))
	} else {
		// Store Windows NSIS installer untouched (already LZMA-compressed, preserves Authenticode bytes).
		if err := writeZipEntry(zw, installerName, installerBytes, zip.Store); err != nil {
			return nil
		}
		checksumLines = append(checksumLines, fmt.Sprintf("%s  %s", protocol.SHA(installerBytes), installerName))
	}
	checksumLines = append(checksumLines, fmt.Sprintf("%s  yue-onboard.json", protocol.SHA(onboardJSON)))
	checksums := strings.Join(checksumLines, "\n") + "\n"
	_ = writeZipEntry(zw, "yue-onboard.json", onboardJSON, zip.Deflate)
	_ = writeZipEntry(zw, "SHA256SUMS.txt", []byte(checksums), zip.Deflate)
	_ = writeZipEntry(zw, "安装与接入说明.txt", []byte(readme), zip.Deflate)
	return nil
}

func writeZipEntry(zw *zip.Writer, name string, data []byte, method uint16) error {
	hdr := &zip.FileHeader{
		Name:     name,
		Method:   method,
		Modified: time.Now().UTC(),
	}
	hdr.SetMode(0644)
	w, err := zw.CreateHeader(hdr)
	if err != nil {
		return err
	}
	_, err = w.Write(data)
	return err
}

func copyZipEntries(dst *zip.Writer, srcBytes []byte) ([]string, error) {
	zr, err := zip.NewReader(bytes.NewReader(srcBytes), int64(len(srcBytes)))
	if err != nil {
		return nil, err
	}
	var checksumLines []string
	for _, f := range zr.File {
		rc, err := f.Open()
		if err != nil {
			return nil, err
		}
		hdr := f.FileHeader
		w, err := dst.CreateHeader(&hdr)
		if err != nil {
			rc.Close()
			return nil, err
		}
		if f.FileInfo().IsDir() {
			rc.Close()
			continue
		}
		if f.Mode()&os.ModeSymlink != 0 {
			if _, err := io.Copy(w, rc); err != nil {
				rc.Close()
				return nil, err
			}
			rc.Close()
			continue
		}
		h := sha256.New()
		if _, err := io.Copy(io.MultiWriter(w, h), rc); err != nil {
			rc.Close()
			return nil, err
		}
		rc.Close()
		checksumLines = append(checksumLines, fmt.Sprintf("%x  %s", h.Sum(nil), f.Name))
	}
	return checksumLines, nil
}

func bundleReadme(target, installerName string, p protocol.OnboardingProfile, token string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "YUE 企业 AI 本地助手 — 一键分发包 (%s)\n", protocol.Version)
	fmt.Fprintf(&b, "========================================\n\n")
	fmt.Fprintf(&b, "所属企业：%s\n", p.TenantName)
	fmt.Fprintf(&b, "工作台地址：%s\n", p.PortalURL)
	fmt.Fprintf(&b, "模型网关：%s\n\n", p.GatewayURL)
	if strings.HasPrefix(target, "windows") {
		fmt.Fprintf(&b, "【Windows 10 / 11 x64 使用步骤】\n")
		fmt.Fprintf(&b, "1. 将本压缩包完整解压到任意目录（保持 %s 与 yue-onboard.json 在同一文件夹）。\n", installerName)
		fmt.Fprintf(&b, "2. 双击运行 %s 完成安装并打开 YUE 本地助手（工作台地址已自动填入）。\n", installerName)
		fmt.Fprintf(&b, "3. 使用企业账号密码或个人 API Key (yue_sk_...) 登录后，即可一键配置 Codex / Claude Code / Cursor / Qwen Code / OpenCode / Cherry Studio，并同步企业技能与 MCP 连接器。\n\n")
	} else if strings.HasPrefix(target, "linux") {
		fmt.Fprintf(&b, "【Linux 使用步骤】\n")
		fmt.Fprintf(&b, "1. 将本压缩包完整解压到工作目录（保持 %s 与 yue-onboard.json 在同一目录）。\n", installerName)
		fmt.Fprintf(&b, "2. 运行 chmod +x ./%s && ./%s 打开本机助手，使用企业账号密码或个人 API Key (yue_sk_...) 登录。\n", installerName, installerName)
		fmt.Fprintf(&b, "3. 登录后即可一键配置本机 AI 客户端并同步企业技能；纯 SSH 终端也可直接运行 ./%s login / sync，或从网页工作台复制一键配置命令。\n\n", installerName)
	} else {
		fmt.Fprintf(&b, "【macOS 使用步骤】\n")
		fmt.Fprintf(&b, "1. 解压本压缩包，可以看到 YUE Workbench.app 和 yue-onboard.json。\n")
		fmt.Fprintf(&b, "2. 双击打开 YUE Workbench.app（工作台地址已自动读取同目录 yue-onboard.json）。\n")
		fmt.Fprintf(&b, "   （若自部署未公证包提示「无法打开/未验证开发者」，可在解压目录打开「终端」执行：xattr -cr \"./YUE Workbench.app\" 后再打开）\n")
		fmt.Fprintf(&b, "3. 使用企业账号密码或个人 API Key (yue_sk_...) 登录后，即可一键配置 Codex / Claude Code / Cursor 等工具并同步企业技能与 MCP 连接器。\n\n")
	}
	fmt.Fprintf(&b, "【校验文件】\n同目录提供 SHA256SUMS.txt，可用于校验分发包内全部文件完整性。\n\n")
	fmt.Fprintf(&b, "安全提示：本分发包不包含任何个人密钥或永久凭证，登录凭证仅加密保存在员工本人电脑。\n")
	return b.String()
}
