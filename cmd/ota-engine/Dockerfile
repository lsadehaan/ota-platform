# The console (web/) is a static export; the engine serves it at / from OTA_WEB_DIR.
FROM node:24-alpine AS web
WORKDIR /web
COPY web/package.json web/package-lock.json ./
RUN npm ci --no-audit --no-fund
COPY web/ ./
RUN npm run build

FROM golang:1.27-bookworm AS builder
WORKDIR /app
COPY go.mod go.sum ./
RUN GOPROXY=https://proxy.golang.org,direct go mod download
COPY . .
# For master keys in an HSM: --build-arg GO_TAGS=pkcs11 --build-arg CGO_ENABLED=1
ARG GO_TAGS=""
ARG CGO_ENABLED=0
RUN CGO_ENABLED=$CGO_ENABLED go build -tags "$GO_TAGS" -o /ota-engine ./cmd/ota-engine

FROM debian:bookworm-slim
RUN apt-get update && apt-get install -y --no-install-recommends \
    ca-certificates && rm -rf /var/lib/apt/lists/*
COPY --from=builder /ota-engine /ota-engine
COPY --from=web /web/out /web
ENV OTA_WEB_DIR=/web
ENTRYPOINT ["/ota-engine"]
