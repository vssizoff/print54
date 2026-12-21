# syntax=docker/dockerfile:1

# --- Mini App static build ---------------------------------------------------
FROM node:22-alpine AS miniapp
WORKDIR /src
COPY package.json package-lock.json ./
COPY shared/ui/package.json shared/ui/
COPY miniapp/package.json miniapp/
COPY desktop/app/frontend/package.json desktop/app/frontend/
RUN npm ci
COPY shared/ui shared/ui
COPY miniapp miniapp
RUN npm run build:miniapp

# --- Go server build ---------------------------------------------------------
FROM golang:1.26-bookworm AS build
WORKDIR /src
COPY shared/contracts shared/contracts
COPY server server
WORKDIR /src/server
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/printserver ./cmd/server

# --- Runtime -----------------------------------------------------------------
FROM debian:bookworm-slim
RUN apt-get update \
    && apt-get install -y --no-install-recommends ca-certificates curl tzdata \
    && rm -rf /var/lib/apt/lists/* \
    && useradd --system --uid 10001 --home-dir /var/lib/print-server --shell /usr/sbin/nologin printserver \
    && mkdir -p /var/lib/print-server/files /var/lib/print-server/miniapp /etc/print-server \
    && chown -R printserver:printserver /var/lib/print-server
COPY --from=build /out/printserver /usr/local/bin/printserver
COPY --from=miniapp /src/miniapp/dist/ /var/lib/print-server/miniapp/
USER printserver
EXPOSE 8080
ENV CONFIG_PATH=/etc/print-server/server.yaml
HEALTHCHECK --interval=15s --timeout=5s --start-period=30s --retries=5 \
    CMD curl -fsS http://127.0.0.1:8080/readyz || exit 1
ENTRYPOINT ["/usr/local/bin/printserver"]
