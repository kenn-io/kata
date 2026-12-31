# Every tool docs/screenshots/generate.sh needs, for hosts that have only
# Docker. The Bun and Playwright images follow package.json and
# web/package.json. mise.lock pins the rest. Build it from the repository root.
FROM jdxcode/mise:2026.12.16@sha256:56408e625c655ac0a9ae581fbfc88f986ac84c2493baa4ece90601d526d872e9 AS mise

FROM oven/bun:1.4.4@sha256:1d22548f177f4ff38e0c15baa3c2c46c6c2060ba2d1bc573bb4720b407548f1d AS bun

FROM golang:1.27.5-bookworm AS go

FROM mcr.microsoft.com/playwright:v1.64.1-noble
RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates \
    curl \
    gcc \
    libc6-dev \
    libsqlite3-dev \
    make \
    python3 \
    && rm -rf /var/lib/apt/lists/*
COPY --from=go /usr/local/go /usr/local/go
ENV PATH=/usr/local/go/bin:$PATH
COPY --from=bun /usr/local/bin/bun /usr/local/bin/bun
COPY --from=mise /usr/local/bin/mise /usr/local/bin/mise
COPY docs/screenshots/mise.toml docs/screenshots/mise.lock /opt/screenshots/
RUN cd /opt/screenshots && export MISE_DATA_DIR=/opt/mise MISE_TRUSTED_CONFIG_PATHS=/opt/screenshots && \
    mise install && \
    find $(mise bin-paths) -mindepth 1 -maxdepth 1 -type f -executable -exec ln -s {} /usr/local/bin/ \;
# The base image's pwuser.
USER 1001:1001
