# syntax=docker/dockerfile:1

FROM golang:1.26-bookworm AS builder
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
ARG TARGETOS=linux
ARG TARGETARCH=amd64
RUN CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} go build -trimpath -ldflags="-s -w" -o /out/acentric-server ./cmd/acentric-server
RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o /out/downloads/linux/amd64/acentric-machine ./cmd/acentric-machine
RUN CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w" -o /out/downloads/linux/arm64/acentric-machine ./cmd/acentric-machine

FROM node:22-bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends ca-certificates curl && rm -rf /var/lib/apt/lists/*
RUN useradd -m -u 10001 acentric && mkdir -p /var/lib/acentric && chown acentric:acentric /var/lib/acentric
COPY --from=builder /out/acentric-server /usr/local/bin/acentric-server
COPY --from=builder /out/downloads /usr/local/share/acentric/downloads
USER acentric
VOLUME ["/var/lib/acentric"]
EXPOSE 8080 9090
HEALTHCHECK --interval=15s --timeout=5s --start-period=10s --retries=3 \
  CMD curl -fsS http://127.0.0.1:8080/v1/health || exit 1
ENTRYPOINT ["/usr/local/bin/acentric-server"]
CMD ["serve", "--addr=:8080", "--data-dir=/var/lib/acentric", "--downloads-dir=/usr/local/share/acentric/downloads"]
