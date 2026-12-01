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
ARG VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
COPY --from=frontend /src/web/out/ ./server/webui/dist/
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -tags embedui -trimpath \
    -ldflags "-s -w -X main.version=${VERSION}" -o /artifex ./cmd/artifex

FROM python:3.12-slim-bookworm
# Runtime tools and Node 20 for Playwright. Browser installation occurs at build time.
RUN apt-get update && apt-get install -y --no-install-recommends \
      ca-certificates ripgrep curl wget vim git jq unzip \
      dnsutils iputils-ping netcat-openbsd inetutils-telnet whois nmap \
    && curl -fsSL https://deb.nodesource.com/setup_24.x | bash - \
    && apt-get install -y --no-install-recommends nodejs \
    && rm -rf /var/lib/apt/lists/*
RUN npm install -g @playwright/mcp@latest @playwright/cli@latest playwright@latest \
    && playwright-cli --help \
    && playwright install --with-deps chromium \
    && rm -rf /var/lib/apt/lists/*
# Stealth browser engine (optional, selected at runtime): CloakBrowser's
# anti-detect Chromium build; the license key is optional at build time.
ARG CLOAKBROWSER_KEY=""
RUN python3 -m pip install --no-cache-dir cloakbrowser playwright
RUN CLOAKBROWSER_LICENSE_KEY="${CLOAKBROWSER_KEY}" python3 -c "import cloakbrowser; cloakbrowser.ensure_binary()" \
    || echo "cloakbrowser binary not downloaded; the engine reports a clear license error at runtime"
WORKDIR /app
COPY --from=backend /artifex /app/artifex
# The supervisor forwards SIGTERM and restarts after a self-update.
COPY start.sh /app/start.sh
COPY browser_engine/ /app/browser_engine/
COPY scripts/browser_engine_smoke.py /app/scripts/browser_engine_smoke.py
RUN chmod +x /app/artifex /app/start.sh
COPY skills/ /app/skills/
COPY LICENSE /app/LICENSE
VOLUME ["/app/data"]
EXPOSE 8787 8788
ENTRYPOINT ["/app/start.sh"]
CMD ["-addr", ":8787", "-proxy", ":8788"]
