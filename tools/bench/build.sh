#!/usr/bin/env bash
# Build ota-engine, db-migrate and simcard for Linux into a directory: build.sh <dir> [amd64|arm64]
set -euo pipefail
cd "$(dirname "$0")/../.."
out="${1:?usage: build.sh <dir> [amd64|arm64]}"
export GOOS=linux GOARCH="${2:-amd64}" CGO_ENABLED=0
mkdir -p "$out"
go build -o "$out/ota-engine" ./cmd/ota-engine
go build -o "$out/db-migrate" ./cmd/db-migrate
go build -o "$out/simcard" ./tools/bench/simcard
