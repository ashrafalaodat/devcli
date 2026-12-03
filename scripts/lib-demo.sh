#!/usr/bin/env bash
# Sourced from the repository root. Never signal an unrelated process based on a
# stale PID alone. NFS keeps running replaced binaries under a .nfs filename.
devctx_demo_inherit_legacy_env() {
  local legacy_name canonical_name
  while IFS= read -r legacy_name; do
    [[ "$legacy_name" == DEVCTL_* ]] || continue
    canonical_name="DEVCTX_${legacy_name#DEVCTL_}"
    # Explicit canonical values, including an empty value, always take priority.
    if [[ ! -v "$canonical_name" ]]; then export "$canonical_name=${!legacy_name}"; fi
  done < <(compgen -e)
}

devctx_demo_prepare_env() {
  local master_key demo_env_tmp demo_transport_tmp demo_line legacy_name canonical_name
  mkdir -p .demo
  chmod 700 .demo
  if [[ ! -f .demo/env ]]; then
    master_key="$(openssl rand -base64 32)"
    cat > .demo/env <<ENV
export DATABASE_URL='postgres://devctl:devctl-dev-only@127.0.0.1:54329/devctl?sslmode=disable'
export DEVCTX_MASTER_KEY='$master_key'
export DEVCTX_ISSUER='http://127.0.0.1:8081/realms/devctl'
export DEVCTX_DEV_HTTP=1
export DEVCTX_DEV_TOKEN_FILE=1
ENV
  fi

  # Refresh generated paths after a move, preserving the encryption key and
  # other saved settings. Shell-quote paths so spaces and apostrophes are safe.
  demo_transport_tmp="$(mktemp .demo/transport-env.XXXXXX)"
  printf 'export %s=%q\n' \
    DEVCTX_LISTEN '127.0.0.1:9090' \
    DEVCTX_API 'https://127.0.0.1:9090' \
    DEVCTX_PUBLIC_URL 'https://127.0.0.1:9090' \
    DEVCTX_CONFIG_DIR "$PWD/.demo/client" \
    DEVCTX_TLS_CERT "$PWD/.demo/tls/server.crt" \
    DEVCTX_TLS_KEY "$PWD/.demo/tls/server.key" \
    DEVCTX_GATEWAY_CA_FILE "$PWD/.demo/tls/ca.crt" \
    DEVCTX_API_CA_FILE "$PWD/.demo/tls/ca.crt" >"$demo_transport_tmp"
  chmod 600 "$demo_transport_tmp"
  mv "$demo_transport_tmp" .demo/transport-env

  demo_env_tmp="$(mktemp .demo/env.XXXXXX)"
  while IFS= read -r demo_line || [[ -n "$demo_line" ]]; do
    case "$demo_line" in
      'export DEVCTX_CONFIG_DIR='* | 'export DEVCTL_CONFIG_DIR='* | source\ *transport-env*) continue ;;
    esac
    # Migrate exported names without evaluating or changing saved credentials,
    # issuer/client JSON, database URLs, or other literal values.
    if [[ "$demo_line" =~ ^export\ (DEVCTL_[A-Za-z0-9_]+)= ]]; then
      legacy_name="${BASH_REMATCH[1]}"
      canonical_name="DEVCTX_${legacy_name#DEVCTL_}"
      # A canonical assignment elsewhere in the file wins over its old alias.
      if grep -q "^export ${canonical_name}=" .demo/env; then continue; fi
      demo_line="${demo_line/#export $legacy_name=/export $canonical_name=}"
    fi
    printf '%s\n' "$demo_line"
  done <.demo/env >"$demo_env_tmp"
  printf 'source %q\n' "$PWD/.demo/transport-env" >>"$demo_env_tmp"
  chmod 600 "$demo_env_tmp"
  mv "$demo_env_tmp" .demo/env
}

devctx_demo_owns_backend() {
  local backend_candidate="$1" backend_exe backend_cwd backend_argv0
  [[ "$backend_candidate" =~ ^[0-9]+$ ]] || return 1
  backend_exe="$(readlink "/proc/$backend_candidate/exe" 2>/dev/null || true)"
  case "$backend_exe" in
    "$PWD/bin/devctxd" | "$PWD/bin/devctxd (deleted)" | "$PWD/bin/devctld" | "$PWD/bin/devctld (deleted)") return 0 ;;
  esac
  [[ "$backend_exe" == "$PWD/bin/.nfs"* ]] || return 1
  backend_cwd="$(readlink "/proc/$backend_candidate/cwd" 2>/dev/null || true)"
  [[ "$backend_cwd" == "$PWD" ]] || return 1
  IFS= read -r -d '' backend_argv0 <"/proc/$backend_candidate/cmdline" || return 1
  case "$backend_argv0" in
    './bin/devctxd' | "$PWD/bin/devctxd" | './bin/devctld' | "$PWD/bin/devctld") return 0 ;;
  esac
  return 1
}

# Keep running, owned data services rather than recreating them for a branding
# change. The normal startup path below still handles missing/unhealthy services.
devctx_demo_services_running() {
  local service container metadata
  local docker_cmd=(env -u DOCKER_HOST -u DOCKER_CONTEXT -u DOCKER_TLS -u DOCKER_TLS_VERIFY -u DOCKER_CERT_PATH docker --host=unix:///var/run/docker.sock)
  for service in postgres keycloak; do
    container="$("${docker_cmd[@]}" compose -f compose.yaml ps --all --quiet "$service")" || return 1
    [[ "$container" =~ ^[a-f0-9]{64}$ ]] || return 1
    metadata="$("${docker_cmd[@]}" inspect --format '{{index .Config.Labels "com.docker.compose.project"}}|{{index .Config.Labels "com.docker.compose.service"}}|{{.State.Running}}' "$container")" || return 1
    [[ "$metadata" == "devctl-demo|$service|true" ]] || return 1
    if [[ "$service" == postgres ]]; then
      [[ "$("${docker_cmd[@]}" inspect --format '{{if .State.Health}}{{.State.Health.Status}}{{end}}' "$container")" == healthy ]] || return 1
    fi
  done
}
