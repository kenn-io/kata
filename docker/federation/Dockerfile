FROM golang:1.27.5-bookworm AS build

WORKDIR /src

# "|" falls back to the source repo on any proxy error, including HTTP/2 stream resets mid-download.
ENV GOPROXY="https://proxy.golang.org|direct"

COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN CGO_ENABLED=0 go build -buildvcs=false -trimpath -o /out/kata ./cmd/kata \
    && install -d -o 65532 -g 65532 /out/data/kata

# The test driver needs a shell, curl, and jq, so it runs in its own image and
# the daemons under test stay distroless.
FROM debian:trixie-slim AS runner

ENV GOTRACEBACK=all

RUN apt-get update \
 && apt-get install -y --no-install-recommends bash ca-certificates curl jq \
 && rm -rf /var/lib/apt/lists/*

COPY --from=build /out/kata /usr/local/bin/kata
COPY --from=build --chown=65532:65532 /out/data/ /data/
COPY docker/federation/runner.sh /usr/local/bin/federation-smoke

USER 65532:65532
ENTRYPOINT ["/usr/local/bin/federation-smoke"]

FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5 AS daemon

ENV GOTRACEBACK=all

COPY --from=build /out/kata /usr/local/bin/kata
COPY --from=build --chown=65532:65532 /out/data/ /data/

USER 65532:65532
ENTRYPOINT ["/usr/local/bin/kata"]
