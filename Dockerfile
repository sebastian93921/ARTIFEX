# Build the frontend and binary from this checkout; no published image is required.
FROM --platform=$BUILDPLATFORM node:24-bookworm-slim AS frontend
WORKDIR /src/web
COPY web/package*.json ./
RUN npm ci
COPY web/ ./
RUN npm run build:static

FROM --platform=$BUILDPLATFORM golang:1.27.3-bookworm AS backend
ARG TARGETOS=linux
ARG TARGETARCH
ARG VERSION
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
COPY --from=frontend /src/web/out/ ./server/webui/dist/
RUN version="${VERSION:-$(cat VERSION 2>/dev/null | tr -d '[:space:]')}"; \
    if [ -z "${version}" ]; then \
      echo "error: VERSION is empty; pass --build-arg VERSION=<x.y.z> or check out the VERSION file" >&2; \
      exit 1; \
    fi; \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -tags embedui -trimpath \
    -ldflags "-s -w -X main.version=${version}" -o /artifex ./cmd/artifex
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath \
    -ldflags "-s -w" -o /artifex-egress ./cmd/artifex-egress

FROM python:3.12-slim-bookworm
# Runtime tools and Node 20 for Playwright. Browser installation occurs at build time.
RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates ripgrep curl wget vim git jq unzip libatomic1 \
      dnsutils iputils-ping netcat-openbsd inetutils-telnet whois nmap \
      podman fuse-overlayfs uidmap slirp4netns \
    && mkdir -p /etc/containers \
    && printf '[storage]\ndriver = "vfs"\nrunroot = "/run/containers/storage"\ngraphroot = "/var/lib/containers/storage"\n' > /etc/containers/storage.conf \
    && printf '[engine]\ncgroup_manager = "cgroupfs"\nevents_logger = "file"\n' > /etc/containers/containers.conf \
    && curl -fsSL https://deb.nodesource.com/setup_24.x | bash - \
    && apt-get install -y --no-install-recommends nodejs \
    && rm -rf /var/lib/apt/lists/*
RUN npm install -g @playwright/mcp@latest @playwright/cli@latest playwright@latest \
    && playwright-cli --help \
    && playwright install --with-deps chromium \
    && rm -rf /var/lib/apt/lists/*
# Stealth browser engine (optional, selected at runtime): patchright's
# anti-detect Chromium build; no vendor key required.
RUN python3 -m pip install --no-cache-dir patchright playwright \
    && patchright install chromium
WORKDIR /app
COPY --from=backend /artifex /app/artifex
# Scoped egress proxy/DNS/relay for nested sandbox containers.
COPY --from=backend /artifex-egress /app/artifex-egress
# The supervisor forwards SIGTERM and restarts after a self-update.
COPY start.sh /app/start.sh
COPY browser_engine/ /app/browser_engine/
COPY scripts/browser_engine_smoke.py /app/scripts/browser_engine_smoke.py
# Remote MCP runtime: the official Streamable HTTP SDK server, reachable only
# over loopback. The Go server owns /mcp and proxies to this process.
COPY adapters/agent/package.json adapters/agent/package-lock.json /app/adapters/agent/
RUN cd /app/adapters/agent && npm ci --omit=dev && npm cache clean --force
COPY adapters/agent/src /app/adapters/agent/src
RUN chmod +x /app/artifex /app/artifex-egress /app/start.sh
COPY skills/ /app/skills/
COPY LICENSE /app/LICENSE
VOLUME ["/app/data"]
EXPOSE 8787 8788
ENTRYPOINT ["/app/start.sh"]
CMD ["-addr", ":8787", "-proxy", ":8788"]
