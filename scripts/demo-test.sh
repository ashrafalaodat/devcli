#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
source scripts/lib-demo.sh
devctx_demo_inherit_legacy_env
export DEVCTX_TEST_DATABASE_URL="${DEVCTX_TEST_DATABASE_URL:-postgres://devctl:devctl-dev-only@127.0.0.1:54329/devctl?sslmode=disable}"
export DEVCTX_TEST_ISSUER="${DEVCTX_TEST_ISSUER:-http://127.0.0.1:8081/realms/devctl}"
go test -race ./internal/... -count=1
go test -race ./tests/integration -count=1 -v
