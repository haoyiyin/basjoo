# syntax=docker/dockerfile:1

# Single ultra-lightweight Go container: embedded SPA + widget SDK + SQLite vector
# store + in-process rate limiter/WebSocket hub + TLS/gzip. Optional Qdrant,
# headless-browser sidecar and local-embedding services live behind Compose profiles.

ARG GO_IMAGE=golang:alpine

FROM node:22-alpine AS frontend-builder

# --- Widget (produces widget/dist/basjoo-widget.min.js) --------------------
WORKDIR /src/widget
COPY widget/package*.json ./
RUN npm ci --no-audit
COPY widget/ ./
RUN npm run build

# --- Vite SPA admin console ------------------------------------------------
WORKDIR /src/frontend-nextjs
ENV NODE_OPTIONS=--max-old-space-size=1024
COPY frontend-nextjs/package*.json ./
# --legacy-peer-deps is required for npm arborist on this lockfile.
RUN npm ci --prefer-offline --no-audit --legacy-peer-deps

# Keep the widget token mirror at the path the prebuild script expects
# (../../widget/src/theme.ts relative to frontend-nextjs/scripts).
COPY widget/src/theme.ts /src/widget/src/theme.ts
COPY frontend-nextjs/tsconfig.json frontend-nextjs/vite.config.ts frontend-nextjs/index.html ./
COPY frontend-nextjs/src ./src
COPY frontend-nextjs/public ./public
COPY frontend-nextjs/scripts ./scripts
RUN npm run build

# --- Go single binary (embeds the built SPA and widget SDK) ----------------
FROM ${GO_IMAGE} AS backend-builder
ARG VERSION=dev
ENV GOTOOLCHAIN=auto CGO_ENABLED=0
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ ./cmd/
COPY internal/ ./internal/
COPY --from=frontend-builder /src/widget/dist/basjoo-widget.min.js internal/web/static/sdk.js
COPY --from=frontend-builder /src/frontend-nextjs/dist/ internal/web/spa/
RUN go build -trimpath -ldflags="-s -w -X main.Version=${VERSION}" -o /out/basjoo ./cmd/basjoo

# --- Minimal runtime -------------------------------------------------------
FROM alpine:3.21
RUN apk add --no-cache ca-certificates tzdata \
    && addgroup -S basjoo \
    && adduser -S -G basjoo basjoo \
    && mkdir -p /app/data /app/ssl \
    && chown -R basjoo:basjoo /app
COPY --from=backend-builder /out/basjoo /usr/local/bin/basjoo
USER basjoo
WORKDIR /app
ENV HOME=/app DATA_DIR=/app/data APP_PORT=8000
EXPOSE 8000 8443
HEALTHCHECK --interval=30s --timeout=5s --start-period=10s --retries=3 CMD ["/usr/local/bin/basjoo", "healthcheck"]
ENTRYPOINT ["/usr/local/bin/basjoo"]
CMD ["serve"]
