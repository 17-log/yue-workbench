# Security Policy

## Supported Versions

Security fixes are applied to the latest `1.0.x` release line on `main`.

## Reporting a Vulnerability

Please **do not** report security vulnerabilities through public GitHub issues.

Instead, report vulnerabilities privately via GitHub Security Advisories (Private Vulnerability Reporting) or contact the project maintainers directly with:

- A clear description of the vulnerability and potential impact
- Steps to reproduce or a minimal proof of concept
- Affected version / edition (`community` or `enterprise`) and deployment configuration

We aim to acknowledge reports within 48 hours and provide a remediation plan or patch promptly.

## Security Architecture & Hardening Controls

- **Password Storage**: Member passwords use salted **Argon2id** (`m=19 MiB, t=2, p=1`, 16-byte CSPRNG salt) with transparent migration from legacy SHA-256 digests on login.
- **Channel & Webhook Secrets**: Upstream provider API keys and webhook signing secrets are encrypted at rest with **AES-256-GCM** (`YUE_CHANNEL_SECRET_KEY` or local key file with `0600` permissions).
- **SSRF Protection**: Outbound webhook and diagnostic HTTP requests enforce `ValidateOutboundURL` and `SafeHTTPClient`, blocking cloud metadata endpoints (`169.254.169.254`, `169.254.170.2`, `100.100.100.200`, `fd00:ec2::254`, `metadata.google.internal`), link-local ranges (`169.254.0.0/16`, `fe80::/10`), and HTTP redirects, and re-validating DNS-resolved IPs immediately before dialing.
- **Reverse Proxy Rate Limiting**: `YUE_TRUST_PROXY` defaults to `false` so `X-Forwarded-For` / `X-Real-IP` cannot be spoofed when exposed directly. Enable `YUE_TRUST_PROXY=true` **only** behind a trusted TLS reverse proxy (Caddy/Nginx).
- **Skill Secret Scanning**: Skill uploads and archives are scanned with embedded Gitleaks rules before publication to block accidental credential leakage.
- **Client Key Storage**: `yue-agent` stores personal API keys and device credentials in the OS keyring (Windows Credential Manager / macOS Keychain / Linux Secret Service) rather than plaintext config files.
- **Strict Content Security Policy**: The embedded web portal enforces `default-src 'self'; script-src 'self'; style-src 'self'; frame-ancestors 'none'` with zero external CDN dependencies.
