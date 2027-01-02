#!/usr/bin/env python3
"""Read-only YUE portal check for the five public CLI builds.

Pass a trusted local release manifest from the same build. Nothing is installed
or executed. Downloads are hashed in memory. Exit 0 for a match, 1 for a failed
portal check, 2 for invalid inputs. The final line is JSON.
"""
import argparse
import hashlib
import http.client
import json
from pathlib import Path
import re
import sys
import urllib.error
import urllib.parse
import urllib.request


FILES = {
    ("linux", "x64"): "yue-linux-x64",
    ("linux", "arm64"): "yue-linux-arm64",
    ("macos", "x64"): "yue-macos-x64",
    ("macos", "arm64"): "yue-macos-arm64",
    ("windows", "x64"): "yue-windows-x64.exe",
}
MAX_ASSET = 128 << 20
MAX_TEXT = 1 << 20


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, req, fp, code, msg, headers, newurl):
        return None


def load_release(path):
    if path.stat().st_size > MAX_TEXT:
        raise ValueError("manifest too large")
    doc = json.loads(path.read_text(encoding="utf-8-sig"))
    if not isinstance(doc, dict) or not isinstance(doc.get("assets"), list):
        raise ValueError("invalid release manifest")
    version = doc.get("version")
    if not isinstance(version, str) or not re.fullmatch(r"[0-9]+[.][0-9]+[.][0-9]+[-+.a-zA-Z0-9]*", version):
        raise ValueError("invalid version")
    expected = {}
    for item in doc["assets"]:
        if not isinstance(item, dict):
            raise ValueError("invalid asset")
        name = FILES.get((item.get("os"), item.get("arch")))
        if not name:
            continue
        sha = item.get("sha256")
        size = item.get("size")
        if name in expected or not isinstance(sha, str) or not re.fullmatch("[a-fA-F0-9]{64}", sha):
            raise ValueError("duplicate entry or invalid SHA-256 for " + name)
        if type(size) is not int or not 0 < size <= MAX_ASSET:
            raise ValueError("invalid size for " + name)
        expected[name] = (size, sha.lower())
    missing = sorted(set(FILES.values()) - set(expected))
    if missing:
        raise ValueError("missing in reference manifest: " + ", ".join(missing))
    return version, expected


def validate_origin(portal):
    parsed = urllib.parse.urlsplit(portal)
    local = parsed.hostname in {"localhost", "127.0.0.1", "::1"}
    if (not parsed.hostname or parsed.username is not None or parsed.query or parsed.fragment
            or parsed.path not in ("", "/") or parsed.port == 0
            or not (parsed.scheme == "https" or (local and parsed.scheme == "http"))):
        raise ValueError("use an HTTPS origin or loopback HTTP origin without credentials")
    return local


def check(portal, local, version, expected):
    opener = urllib.request.build_opener(*([urllib.request.ProxyHandler({})] if local else []), NoRedirect())
    origin = portal.rstrip("/")

    def fetch(path):
        response = opener.open(origin + path, timeout=30)
        if response.status != 200:
            response.close()
            raise ValueError("unexpected status for " + path)
        return response

    def read_text(path):
        with fetch(path) as response:
            raw = response.read(MAX_TEXT + 1)
        if len(raw) > MAX_TEXT:
            raise ValueError("oversized " + path)
        return raw.decode("utf-8")

    guide = read_text("/cli-install.md")
    sums = read_text("/downloads/cli/SHA256SUMS.txt")
    errors = []
    passed = []
    if not re.search(r"(?m)^- CLI 版本[：:]\s*" + re.escape(version) + r"\s*$", guide):
        errors.append("install guide version mismatch")
    if origin + "/downloads/cli/SHA256SUMS.txt" not in guide:
        errors.append("install guide points to a different origin")
    for name, (size, sha) in sorted(expected.items()):
        problems = []
        rows = [s for s in guide.splitlines() if s.startswith("|") and name in s]
        if len(rows) != 1 or sha not in rows[0].lower():
            problems.append("guide")
        digests = [s.split()[0].lower() for s in sums.splitlines()
                   if len(s.split()) == 2 and s.split()[1] == name]
        if digests != [sha]:
            problems.append("checksums")
        try:
            with fetch("/downloads/cli/" + name) as response:
                count, digest = 0, hashlib.sha256()
                while count <= size:
                    block = response.read(min(256 * 1024, size + 1 - count))
                    if not block:
                        break
                    count += len(block)
                    digest.update(block)
                if count != size or digest.hexdigest() != sha:
                    problems.append("download size or SHA-256")
        except urllib.error.HTTPError as exc:
            problems.append("HTTP " + str(exc.code))
            exc.close()
        except (OSError, ValueError, http.client.HTTPException) as exc:
            problems.append(type(exc).__name__)
        if problems:
            errors.append(name + ": " + ", ".join(problems))
        else:
            passed.append(name)
    return {"ok": not errors, "version": version, "passed": passed, "errors": errors}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--portal", required=True, help="e.g. http://127.0.0.1:8780")
    parser.add_argument("--manifest", required=True, type=Path, help="trusted local cli-release.json")
    args = parser.parse_args()
    try:
        version, expected = load_release(args.manifest)
        local = validate_origin(args.portal)
    except (ValueError, TypeError, OSError) as exc:
        print(json.dumps({"ok": False, "error": str(exc)}))
        return 2
    try:
        result = check(args.portal, local, version, expected)
    except (ValueError, TypeError, OSError, http.client.HTTPException) as exc:
        print(json.dumps({"ok": False, "error": str(exc)}))
        return 1
    print(json.dumps(result))
    return 0 if result["ok"] else 1


if __name__ == "__main__":
    sys.exit(main())
