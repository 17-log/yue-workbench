#!/usr/bin/env python3
"""Generate signature-preserving enterprise distribution bundles offline.

Each bundle ZIP packs the untouched universal platform installer alongside a
pre-filled yue-onboard.json (non-secret bootstrap metadata), SHA-256 manifest,
and quick-start instructions.
"""
from __future__ import annotations

import argparse
import base64
import hashlib
import json
from datetime import datetime, timezone
from pathlib import Path
import stat
import zipfile

TARGETS = [
    ("windows-x64", "YUE-Workbench-Windows-x64-Setup.exe", "YUE-Workbench-Windows-x64-Bundle.zip"),
    ("macos-arm64", "YUE-Workbench-macOS-Apple-Silicon.zip", "YUE-Workbench-macOS-Apple-Silicon-Bundle.zip"),
    ("macos-x64", "YUE-Workbench-macOS-Intel.zip", "YUE-Workbench-macOS-Intel-Bundle.zip"),
    ("linux-x64", "YUE-Workbench-Linux-x64", "YUE-Workbench-Linux-x64-Bundle.zip"),
    ("linux-arm64", "YUE-Workbench-Linux-arm64", "YUE-Workbench-Linux-arm64-Bundle.zip"),
]


def sha256_bytes(data: bytes) -> str:
    return hashlib.sha256(data).hexdigest()


def build_readme(target: str, installer: str, profile: dict, token: str) -> str:
    lines = [
        "YUE 企业 AI 本地助手 — 一键分发包",
        "========================================",
        "",
        f"所属企业：{profile['tenant_name']}",
        f"工作台地址：{profile['portal_url']}",
        f"模型网关：{profile['gateway_url']}",
        "",
    ]
    if target.startswith("windows"):
        lines += [
            "【Windows 10 / 11 x64 使用步骤】",
            f"1. 将本压缩包完整解压（保持 {installer} 与 yue-onboard.json 在同一目录）。",
            f"2. 双击运行 {installer} 完成安装并打开 YUE 本地助手（工作台地址已自动填入）。",
            "3. 使用企业账号密码或个人 API Key (yue_sk_...) 登录后，即可一键配置 Codex / Claude Code / Cursor 等工具并同步企业技能。",
            "",
        ]
    elif target.startswith("linux"):
        lines += [
            "【Linux 使用步骤】",
            f"1. 将本压缩包完整解压（保持 {installer} 与 yue-onboard.json 在同一目录）。",
            f"如包内含 yue-{target}，可直接运行 ./yue-{target} help 查看命令行用法。",
            f"2. 在终端运行：chmod +x ./{installer} && ./{installer}",
            f"3. 使用企业账号密码或个人 API Key (yue_sk_...) 登录后，即可一键配置本机 AI 客户端并同步企业技能（纯 SSH 环境可使用 ./{installer} login / sync）。",
            "",
        ]
    else:
        lines += [
            "【macOS 使用步骤】",
            "1. 解压本压缩包，可见 YUE Workbench.app 与 yue-onboard.json。",
            "2. 双击打开 YUE Workbench.app，程序将自动读取同目录的 yue-onboard.json。",
            "   （若提示无法验证开发者，可在终端执行：xattr -cr \"./YUE Workbench.app\" 后再打开）",
            "3. 使用企业账号密码或个人 API Key (yue_sk_...) 登录后，即可一键配置 Codex / Claude Code / Cursor 等工具并同步企业技能。",
            "",
        ]
    lines += [
        "【校验文件】",
        "同目录提供 SHA256SUMS.txt，可用于校验分发包内全部文件完整性。",
        "",
        "安全提示：本分发包不包含任何个人密钥或永久凭证，登录凭证仅加密保存在员工本人电脑。",
        "",
    ]
    return "\n".join(lines)


def main() -> None:
    parser = argparse.ArgumentParser(description="Generate YUE enterprise distribution bundles")
    parser.add_argument("--dist", required=True, help="Directory with universal installers")
    parser.add_argument("--out", required=True, help="Output directory for bundle ZIPs")
    parser.add_argument("--portal", required=True, help="Enterprise portal origin URL (e.g. https://ai.company.com)")
    parser.add_argument("--gateway", default="", help="Optional separate gateway origin URL")
    parser.add_argument("--tenant", required=True, help="Enterprise display name")
    parser.add_argument("--trust-root", default="", help="Optional Ed25519 trust root public key (base64)")
    parser.add_argument("--allow-http", action="store_true", help="Allow LAN HTTP portal URL (self-hosted intranet)")
    args = parser.parse_args()

    dist_dir = Path(args.dist)
    out_dir = Path(args.out)
    out_dir.mkdir(parents=True, exist_ok=True)

    portal = args.portal.rstrip("/")
    gateway = (args.gateway.rstrip("/") if args.gateway else portal) + "/gateway/v1"
    profile = {
        "schema": "yue.onboarding.v1",
        "portal_url": portal,
        "gateway_url": gateway,
        "tenant_name": args.tenant,
        "generated_at": datetime.now(timezone.utc).strftime("%Y-%m-%dT%H:%M:%SZ"),
    }
    if args.trust_root:
        profile["trust_root"] = args.trust_root
    if args.allow_http:
        profile["allow_http"] = True

    onboard_bytes = (json.dumps(profile, ensure_ascii=False, indent=2) + "\n").encode("utf-8")
    token = "yue1:" + base64.urlsafe_b64encode(
        json.dumps(profile, ensure_ascii=False, separators=(",", ":")).encode("utf-8")
    ).decode("ascii").rstrip("=")

    (out_dir / "yue-onboard.json").write_bytes(onboard_bytes)
    (out_dir / "yue-onboard-token.txt").write_text(token + "\n", encoding="utf-8")

    generated = 0
    for target, installer_name, bundle_name in TARGETS:
        src = dist_dir / installer_name
        if not src.is_file():
            print(f"[skip] missing {src}")
            continue
        raw = src.read_bytes()
        bundle_path = out_dir / bundle_name
        readme = build_readme(target, installer_name, profile, token).encode("utf-8")
        checksum_lines: list[str] = []
        with zipfile.ZipFile(bundle_path, "w") as zf:
            if target.startswith("macos-"):
                with zipfile.ZipFile(src, "r") as src_zip:
                    for info in src_zip.infolist():
                        entry_bytes = src_zip.read(info.filename)
                        zf.writestr(info, entry_bytes)
                        if not info.is_dir() and not stat.S_ISLNK(info.external_attr >> 16):
                            checksum_lines.append(f"{sha256_bytes(entry_bytes)}  {info.filename}")
            elif target.startswith("linux-"):
                binaries = [(installer_name, raw)]
                cli = dist_dir / f"yue-{target}"
                if cli.is_file():
                    binaries.append((cli.name, cli.read_bytes()))
                for name, data in binaries:
                    info = zipfile.ZipInfo(name)
                    info.create_system = 3
                    info.compress_type = zipfile.ZIP_DEFLATED
                    info.external_attr = 0o755 << 16
                    zf.writestr(info, data)
                    checksum_lines.append(f"{sha256_bytes(data)}  {name}")
            else:
                zf.writestr(installer_name, raw, compress_type=zipfile.ZIP_STORED)
                checksum_lines.append(f"{sha256_bytes(raw)}  {installer_name}")
            checksum_lines.append(f"{sha256_bytes(onboard_bytes)}  yue-onboard.json")
            checksums = ("\n".join(checksum_lines) + "\n").encode("utf-8")
            zf.writestr("yue-onboard.json", onboard_bytes, compress_type=zipfile.ZIP_DEFLATED)
            zf.writestr("SHA256SUMS.txt", checksums, compress_type=zipfile.ZIP_DEFLATED)
            zf.writestr("安装与接入说明.txt", readme, compress_type=zipfile.ZIP_DEFLATED)
        print(f"[ok] {bundle_path} ({bundle_path.stat().st_size:,} bytes)")
        generated += 1

    if generated == 0:
        raise SystemExit("No installers found in --dist. Run ./packaging/build.sh first.")
    print(f"Done. Generated {generated} bundle(s) + yue-onboard.json in {out_dir}")


if __name__ == "__main__":
    main()
