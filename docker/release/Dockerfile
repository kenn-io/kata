FROM --platform=$BUILDPLATFORM oven/bun:1.4.4 AS bun

# The web bundle is platform-independent, so build it once on the builder.
FROM --platform=$BUILDPLATFORM node:26.12.1-bookworm AS web
COPY --from=bun /usr/local/bin/bun /usr/local/bin/bun

WORKDIR /src
COPY package.json bun.lock ./
COPY web/package.json web/
COPY packages/kata-ui/package.json packages/kata-ui/
# @kenn-io/kit-ui is a commit-pinned public git dependency; git ships in the
# node:bookworm image.
RUN bun install --frozen-lockfile

COPY . .
RUN cd web && bun run build && bun run scripts/validate-assets.ts dist

FROM --platform=$BUILDPLATFORM golang:1.27.5-bookworm AS build

# "|" falls back to the source repo on any proxy error, including HTTP/2 stream resets mid-download.
ENV GOPROXY="https://proxy.golang.org|direct"

WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download

COPY . .
RUN rm -rf internal/web/dist
COPY --from=web /src/web/dist internal/web/dist

ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
ARG COMMIT=unknown
ARG BUILD_DATE=unknown
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -buildvcs=false \
      -ldflags "-s -w -X go.kenn.io/kata/internal/version.Version=${VERSION} -X go.kenn.io/kata/internal/version.Commit=${COMMIT} -X go.kenn.io/kata/internal/version.BuildDate=${BUILD_DATE}" \
      -o /out/kata ./cmd/kata

# The final image has no shell to create these, so stage them here. An empty
# /data and home give new volumes the runtime user's ownership.
RUN mkdir -p /runtime/etc /runtime/data /runtime/home/kata /runtime/usr/local/bin \
    && printf '%s\n' 'root:x:0:0:root:/root:/sbin/nologin' 'nobody:x:65534:65534:nobody:/nonexistent:/sbin/nologin' 'kata:x:1000:1000:kata:/home/kata:/sbin/nologin' > /runtime/etc/passwd \
    && printf '%s\n' 'root:x:0:' 'nogroup:x:65534:' 'kata:x:1000:' > /runtime/etc/group \
    && cp /out/kata /runtime/usr/local/bin/kata \
    && chown -R 1000:1000 /runtime/data /runtime/home/kata

FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5

COPY --from=build /runtime/ /

ENV KATA_HOME=/data
WORKDIR /data
USER 1000:1000
ENTRYPOINT ["/usr/local/bin/kata"]
CMD ["daemon", "start", "--foreground"]
