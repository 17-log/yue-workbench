# syntax=docker/dockerfile:1.7
ARG EDITION=community
ARG VERSION=1.3.0

FROM golang:1.26-alpine AS builder
ARG EDITION
ARG VERSION
ARG TARGETOS=linux
ARG TARGETARCH
WORKDIR /src
RUN apk add --no-cache ca-certificates git
COPY go.mod go.sum ./
RUN go mod download
COPY docs ./docs
COPY cmd ./cmd
COPY internal ./internal
COPY protocol ./protocol
RUN set -e; BUILD_TAGS=""; \
    if [ "${EDITION}" = "enterprise" ]; then BUILD_TAGS="-tags enterprise"; fi; \
    CGO_ENABLED=0 GOOS="${TARGETOS:-linux}" GOARCH="${TARGETARCH}" \
      go build -trimpath -buildvcs=false ${BUILD_TAGS} -o /out/yue-server ./cmd/yue-server

RUN <<'SH'
set -eu
CLI_VERSION="${VERSION#v}"
case "$CLI_VERSION" in ''|*[!a-zA-Z0-9.+-]*) exit 1 ;; esac
mkdir -p /opt/yue/cli-release
out=/opt/yue/cli-release
printf '{"version":"%s","published_at":"%s","notes":"","assets":[' "$CLI_VERSION" "$(date -u +%Y-%m-%dT%H:%M:%SZ)" > "$out/cli-release.json"
sep=""
for target in linux-x64 linux-arm64 macos-arm64 macos-x64 windows-x64; do
    os="${target%-*}"
    arch="${target#*-}"
    goos="$os"
    file="yue-$target"
    case "$os" in macos) goos=darwin ;; windows) file="$file.exe" ;; esac
    goarch=arm64
    if [ "$arch" = x64 ]; then goarch=amd64; fi
    CGO_ENABLED=0 GOOS="$goos" GOARCH="$goarch" \
        go build -trimpath -buildvcs=false -ldflags "-X github.com/17-log/yue-workbench/internal/agent.buildVersion=${CLI_VERSION}" -o "$out/$file" ./cmd/yue
    digest=$(sha256sum "$out/$file")
    size=$(wc -c < "$out/$file" | tr -d '[:space:]')
    printf '%s{"os":"%s","arch":"%s","file":"%s","sha256":"%s","size":%s}' \
        "$sep" "$os" "$arch" "$file" "${digest%% *}" "$size" >> "$out/cli-release.json"
    sep=,
done
printf ']}\n' >> "$out/cli-release.json"
chmod 0755 "$out" "$out"/yue-*
chmod 0644 "$out/cli-release.json"
SH

FROM alpine:3.21
ARG EDITION
ARG VERSION
LABEL org.opencontainers.image.title="YUE AI Workbench" \
      org.opencontainers.image.description="Self-hosted AI Gateway, Client Setup & Team Skill Distribution Workbench" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.vendor="YUE AI Workbench Contributors" \
      io.yue.edition="${EDITION}"

RUN apk add --no-cache ca-certificates tzdata wget \
    && adduser -D -H -u 10001 yue \
    && mkdir -p /data /dist \
    && chown -R yue:yue /data /dist
WORKDIR /app
COPY --from=builder /out/yue-server /usr/local/bin/yue-server
COPY --from=builder /opt/yue/cli-release /opt/yue/cli-release
USER yue
ENV YUE_EDITION=${EDITION} \
    YUE_CLI_RELEASE_DIR=/opt/yue/cli-release \
    YUE_AUTO_INIT=true \
    YUE_LISTEN=0.0.0.0:8780 \
    YUE_DATA_DIR=/data
EXPOSE 8780
VOLUME ["/data", "/dist"]
HEALTHCHECK --interval=15s --timeout=5s --start-period=10s --retries=3 \
  CMD wget -qO- http://127.0.0.1:8780/readyz || exit 1
ENTRYPOINT ["/usr/local/bin/yue-server"]
CMD ["-downloads", "/dist"]
