# syntax=docker/dockerfile:1
#
# The Acentric server.
#
#   docker build -t acentric-runtime .
#   docker buildx build --platform linux/amd64,linux/arm64 -t acentric-runtime .
#
# The Go programs are built once, on the system that builds, for every system they are for. What
# the server runs with (workerd, and Node for the Claude plan's SDK) is installed for the system
# the image is for. The image is Debian, not Alpine: workerd has no build for Alpine's C library.

FROM --platform=$BUILDPLATFORM golang:1.26-bookworm AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG TARGETOS
ARG TARGETARCH
ARG VERSION=dev
ARG CHANNEL=nightly
ENV CGO_ENABLED=0
RUN set -eu; \
    ldflags="-s -w -X github.com/acentricai/acentric-runtime/internal/protocol.Version=${VERSION} -X github.com/acentricai/acentric-runtime/internal/protocol.Channel=${CHANNEL}"; \
    GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -ldflags="$ldflags" -o /out/acentric-server ./cmd/acentric-server; \
    # The machine program, for every system a machine may be: the server hands it out.
    for target in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64; do \
      GOOS=${target%/*} GOARCH=${target#*/} go build -trimpath -ldflags="$ldflags" \
        -o /out/downloads/${target}/acentric-machine ./cmd/acentric-machine; \
    done

# workerd, which agents' code runs in: the same release the original engine was pinned to, for the
# system the image is for, checked against what npm says it is.
FROM --platform=$BUILDPLATFORM node:22-bookworm-slim AS workerd
ARG TARGETARCH
ARG WORKERD_VERSION=1.20261110.1
ARG WORKERD_SHA512_AMD64=i4080Pp6Q0nwS8OMqt3cbpJoWvbCrIlFKa+4Inbn+y2pWKTVsq6F9bgdi0l8CBZPMszd03gDlQR++dqMbErh2Q==
ARG WORKERD_SHA512_ARM64=0l+JyYWOhEzTs7yOkIdf1ZzcXd9WalPZ1kD0bBAobFvDhO/1jBnQkS4rzzyUkGV7g8pb3dkfrBP9c2ZiRLOfdw==
WORKDIR /workerd
RUN set -eu; \
    case "$TARGETARCH" in \
      amd64) pkg=workerd-linux-64; want=$WORKERD_SHA512_AMD64 ;; \
      arm64) pkg=workerd-linux-arm64; want=$WORKERD_SHA512_ARM64 ;; \
      *) echo "workerd has no build for $TARGETARCH" >&2; exit 1 ;; \
    esac; \
    npm pack --silent "@cloudflare/${pkg}@${WORKERD_VERSION}" >/dev/null; \
    got=$(node -e "process.stdout.write(require('crypto').createHash('sha512').update(require('fs').readFileSync(process.argv[1])).digest('base64'))" "cloudflare-${pkg}-${WORKERD_VERSION}.tgz"); \
    if [ "$got" != "$want" ]; then echo "workerd ${WORKERD_VERSION} for ${TARGETARCH} is not what npm said it is" >&2; exit 1; fi; \
    tar -xzf "cloudflare-${pkg}-${WORKERD_VERSION}.tgz"; \
    install -m 0755 package/bin/workerd /workerd/workerd

FROM node:22-bookworm-slim
# ca-certificates: what workerd and the server check the sites they call against.
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl ffmpeg && rm -rf /var/lib/apt/lists/*
# /backups is where the recipes put the server's own backups, on a volume apart from the data's:
# it is the server's user's, as a volume made on it is too.
RUN useradd -m -u 10001 acentric && mkdir -p /var/lib/acentric /backups && chown acentric:acentric /var/lib/acentric /backups
COPY --from=workerd /workerd/workerd /usr/local/bin/workerd
COPY --from=builder /out/acentric-server /usr/local/bin/acentric-server
COPY --from=builder /out/downloads /usr/local/share/acentric/downloads
# Where it listens and what it keeps, as its settings name them ([SRV-037]): every address of the
# container, since what is in front reaches it there.
ENV ACENTRIC_HOST=0.0.0.0 \
    ACENTRIC_PORT=4000 \
    ACENTRIC_DATA=/var/lib/acentric \
    ACENTRIC_DOWNLOADS=/usr/local/share/acentric/downloads
USER acentric
VOLUME ["/var/lib/acentric"]
EXPOSE 4000
HEALTHCHECK --interval=15s --timeout=5s --start-period=10s --retries=3 \
  CMD curl -fsS "http://127.0.0.1:${ACENTRIC_PORT}/health" || exit 1
ENTRYPOINT ["/usr/local/bin/acentric-server"]
CMD ["serve"]
