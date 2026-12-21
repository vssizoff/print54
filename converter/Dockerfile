# syntax=docker/dockerfile:1

# --- Go converter build ------------------------------------------------------
FROM golang:1.26-bookworm AS build
WORKDIR /src
COPY shared/contracts shared/contracts
COPY converter converter
WORKDIR /src/converter
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags="-s -w" -o /out/converter ./cmd/converter

# --- Runtime with LibreOffice headless --------------------------------------
FROM debian:bookworm-slim
RUN apt-get update \
    && apt-get install -y --no-install-recommends \
        ca-certificates curl \
        libreoffice-writer libreoffice-calc libreoffice-impress \
        fonts-dejavu-core fonts-liberation \
    && rm -rf /var/lib/apt/lists/* \
    && useradd --system --uid 10002 --home-dir /tmp/converter-home --shell /usr/sbin/nologin converter \
    && mkdir -p /tmp/converter-work /tmp/converter-home \
    && chown -R converter:converter /tmp/converter-work /tmp/converter-home
COPY --from=build /out/converter /usr/local/bin/converter
USER converter
EXPOSE 8090
ENV CONVERTER_LISTEN=:8090 \
    SOFFICE_PATH=/usr/bin/soffice \
    CONVERTER_WORK_DIR=/tmp/converter-work \
    CONVERTER_MAX_PARALLEL=2 \
    CONVERTER_TIMEOUT_SECONDS=120 \
    HOME=/tmp/converter-home
HEALTHCHECK --interval=15s --timeout=10s --start-period=20s --retries=5 \
    CMD curl -fsS http://127.0.0.1:8090/healthz || exit 1
ENTRYPOINT ["/usr/local/bin/converter"]
