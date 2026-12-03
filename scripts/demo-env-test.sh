#!/usr/bin/env bash
set -euo pipefail

# Exercise generated demo configuration without Docker, Kubernetes, or a server.
# Never trace these checks: the environment includes the database encryption key.
set +x
script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
source "$script_dir/lib-demo.sh"
test_root="$(mktemp -d "${TMPDIR:-/tmp}/devctx-demo-env.XXXXXXXX")"
trap 'rm -rf -- "$test_root"' EXIT
umask 077

fail() {
  printf 'Demo environment regression failed: %s\n' "$1" >&2
  exit 1
}

prepare() {
  (cd -- "$1" && devctx_demo_prepare_env) || fail 'environment preparation'
}

read_key() {
  (source "$1/.demo/env" && printf '%s' "$DEVCTX_MASTER_KEY")
}

check_environment() {
  local repo_path="$1" expected_key="$2" expected_custom="${3:-}"
  # The saved environment must work from any working directory and must not rely
  # on configuration inherited from the caller's shell.
  (
    cd -- "$test_root/unrelated" || exit 1
    unset DEVCTX_API DEVCTX_PUBLIC_URL DEVCTX_LISTEN DEVCTX_CONFIG_DIR
    unset DEVCTX_TLS_CERT DEVCTX_TLS_KEY DEVCTX_GATEWAY_CA_FILE DEVCTX_API_CA_FILE
    unset DEVCTX_MASTER_KEY DEVCTX_DEMO_TEST_CUSTOM
    unset DEVCTL_API DEVCTL_PUBLIC_URL DEVCTL_LISTEN DEVCTL_CONFIG_DIR
    unset DEVCTL_TLS_CERT DEVCTL_TLS_KEY DEVCTL_GATEWAY_CA_FILE DEVCTL_API_CA_FILE
    unset DEVCTL_MASTER_KEY DEVCTL_DEMO_TEST_CUSTOM DEVCTL_ISSUER DEVCTX_ISSUER
    source "$repo_path/.demo/env" || exit 1
    [[ "$DEVCTX_MASTER_KEY" == "$expected_key" &&
      "$DEVCTX_LISTEN" == '127.0.0.1:9090' &&
      "$DEVCTX_API" == 'https://127.0.0.1:9090' &&
      "$DEVCTX_PUBLIC_URL" == 'https://127.0.0.1:9090' &&
      "$DEVCTX_CONFIG_DIR" == "$repo_path/.demo/client" &&
      "$DEVCTX_TLS_CERT" == "$repo_path/.demo/tls/server.crt" &&
      "$DEVCTX_TLS_KEY" == "$repo_path/.demo/tls/server.key" &&
      "$DEVCTX_GATEWAY_CA_FILE" == "$repo_path/.demo/tls/ca.crt" &&
      "$DEVCTX_API_CA_FILE" == "$repo_path/.demo/tls/ca.crt" &&
      "$DEVCTX_ISSUER" == 'http://127.0.0.1:8081/realms/devctl' &&
      "${DEVCTX_DEMO_TEST_CUSTOM:-}" == "$expected_custom" ]]
  ) || fail 'generated values or preserved key/custom setting'
  [[ "$(stat -c '%a' -- "$repo_path/.demo/env")" == 600 ]] || fail 'env permissions'
  [[ "$(stat -c '%a' -- "$repo_path/.demo/transport-env")" == 600 ]] || fail 'transport-env permissions'
}

mkdir -p -- "$test_root/unrelated"
original_repo="$test_root/before's checkout"
moved_repo="$test_root/after's checkout"
mkdir -p -- "$original_repo/.demo"
prepare "$original_repo"
fresh_key="$(read_key "$original_repo")"
[[ -n "$fresh_key" ]] || fail 'fresh encryption key missing'
check_environment "$original_repo" "$fresh_key"
printf '%s\n' "export DEVCTX_DEMO_TEST_CUSTOM='preserve-me'" >>"$original_repo/.demo/env"

mv -- "$original_repo" "$moved_repo"
prepare "$moved_repo"
check_environment "$moved_repo" "$fresh_key" 'preserve-me'
if grep -Fq -- "$original_repo" "$moved_repo/.demo/env" "$moved_repo/.demo/transport-env"; then
  fail 'old checkout path remains after relocation'
fi
cp -- "$moved_repo/.demo/env" "$test_root/env-before-repeat"
cp -- "$moved_repo/.demo/transport-env" "$test_root/transport-before-repeat"
prepare "$moved_repo"
cmp -s -- "$moved_repo/.demo/env" "$test_root/env-before-repeat" || fail 'env changed on repeated preparation'
cmp -s -- "$moved_repo/.demo/transport-env" "$test_root/transport-before-repeat" || fail 'transport-env changed on repeated preparation'

# Reproduce the previous format after its original checkout has been removed.
legacy_repo="$test_root/legacy's moved checkout"
removed_repo="$test_root/removed-checkout"
mkdir -p -- "$legacy_repo/.demo"
legacy_key="$(openssl rand -base64 32)"
{
  printf 'export DEVCTL_MASTER_KEY=%q\n' "$legacy_key"
  printf '%s\n' "export DATABASE_URL='postgres://devctl:devctl-dev-only@127.0.0.1:54329/devctl?sslmode=disable'"
  printf '%s\n' "export DEVCTL_ISSUER='http://127.0.0.1:8081/realms/devctl'"
  printf "export DEVCTL_OIDC_CONFIG='%s'\n" '{"issuer":"http://127.0.0.1:8081/realms/devctl","client_id":"devctl-cli","audience":"devctl-api"}'
  printf '%s\n' "export DEVCTL_DEMO_TEST_CUSTOM='legacy-preserved'"
  printf 'export DEVCTL_CONFIG_DIR=%q\n' "$removed_repo/.demo/client"
  printf 'source %q\n' "$removed_repo/.demo/transport-env"
} >"$legacy_repo/.demo/env"
chmod 644 -- "$legacy_repo/.demo/env"
prepare "$legacy_repo"
check_environment "$legacy_repo" "$legacy_key" 'legacy-preserved'
if grep -Fq -- "$removed_repo" "$legacy_repo/.demo/env" "$legacy_repo/.demo/transport-env"; then
  fail 'legacy checkout path remains after migration'
fi
if grep -q '^export DEVCTL_' "$legacy_repo/.demo/env"; then fail 'legacy exported names were not migrated'; fi
(
  source "$legacy_repo/.demo/env"
  [[ "$DATABASE_URL" == 'postgres://devctl:devctl-dev-only@127.0.0.1:54329/devctl?sslmode=disable' ]]
  [[ "$DEVCTX_OIDC_CONFIG" == '{"issuer":"http://127.0.0.1:8081/realms/devctl","client_id":"devctl-cli","audience":"devctl-api"}' ]]
) || fail 'saved database/issuer/client values changed during rename'

# Canonical exports win regardless of the order of the legacy alias, including
# a deliberately empty canonical security/development flag.
printf '%s\n' "export DEVCTX_DEV_HTTP=''" "export DEVCTL_DEV_HTTP=1" >>"$legacy_repo/.demo/env"
prepare "$legacy_repo"
(unset DEVCTX_DEV_HTTP; source "$legacy_repo/.demo/env"; [[ -v DEVCTX_DEV_HTTP && -z "$DEVCTX_DEV_HTTP" ]]) || fail 'legacy flag overrode canonical empty value'
(
  export DEVCTL_API='https://legacy.example.test' DEVCTL_DEV_HTTP=1
  export DEVCTX_DEV_HTTP=''
  unset DEVCTX_API
  devctx_demo_inherit_legacy_env
  [[ "$DEVCTX_API" == 'https://legacy.example.test' && -z "$DEVCTX_DEV_HTTP" ]]
) || fail 'legacy process environment fallback/precedence'

# Both executable names are owned during an in-place rename. The helper must
# still reject a completely unrelated process instead of signaling it.
backend_fixture="$test_root/backend"
mkdir -p "$backend_fixture/bin"
for executable in devctld devctxd; do
  cp /bin/sleep "$backend_fixture/bin/$executable"
  "$backend_fixture/bin/$executable" 30 &
  fixture_pid=$!
  for attempt in {1..50}; do
    [[ "$(readlink "/proc/$fixture_pid/exe" 2>/dev/null || true)" == "$backend_fixture/bin/$executable" ]] && break
    sleep 0.01
  done
  (cd "$backend_fixture" && devctx_demo_owns_backend "$fixture_pid") || { kill "$fixture_pid"; fail 'owned backend name rejected'; }
  kill "$fixture_pid"
  wait "$fixture_pid" 2>/dev/null || true
done
/bin/sleep 30 &
fixture_pid=$!
if (cd "$backend_fixture" && devctx_demo_owns_backend "$fixture_pid"); then kill "$fixture_pid"; fail 'unrelated process accepted'; fi
kill "$fixture_pid"
wait "$fixture_pid" 2>/dev/null || true
printf '%s\n' 'Demo environment relocation, product-rename compatibility and backend ownership regressions passed.'
