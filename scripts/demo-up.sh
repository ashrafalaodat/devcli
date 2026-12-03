#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
source scripts/lib-demo.sh
devctx_demo_inherit_legacy_env
umask 077
mkdir -p .demo/tls
chmod 700 .demo .demo/tls
devctx_demo_prepare_env
if [[ ! -f .demo/tls/server.crt ]] || ! openssl x509 -checkend 86400 -noout -in .demo/tls/server.crt >/dev/null; then
  openssl req -x509 -newkey rsa:2048 -nodes -sha256 -days 30 \
    -subj /CN=devctx-local-demo-CA -keyout .demo/tls/ca.key -out .demo/tls/ca.crt >/dev/null 2>&1
  openssl req -new -newkey rsa:2048 -nodes -sha256 -subj /CN=localhost \
    -keyout .demo/tls/server.key -out .demo/tls/server.csr >/dev/null 2>&1
  cat > .demo/tls/server.ext <<'EXT'
subjectAltName=DNS:localhost,IP:127.0.0.1,IP:::1
basicConstraints=CA:FALSE
keyUsage=digitalSignature,keyEncipherment
extendedKeyUsage=serverAuth
EXT
  openssl x509 -req -sha256 -days 30 -in .demo/tls/server.csr \
    -CA .demo/tls/ca.crt -CAkey .demo/tls/ca.key -CAcreateserial \
    -extfile .demo/tls/server.ext -out .demo/tls/server.crt >/dev/null 2>&1
fi
./scripts/migrate-keycloak.sh
if devctx_demo_services_running; then
  echo 'Reusing the running demo PostgreSQL and Keycloak services; existing data and identities are retained.'
else
  docker --host=unix:///var/run/docker.sock compose -f compose.yaml up -d --build --wait postgres keycloak
fi
ready=0
for attempt in {1..120}; do
  if curl --max-time 2 -fsS http://127.0.0.1:8081/realms/devctl/.well-known/openid-configuration >/dev/null 2>&1; then ready=1; break; fi
  sleep 2
done
if [[ "$ready" != 1 ]]; then echo 'Keycloak failed readiness; inspect docker compose logs keycloak' >&2; exit 1; fi
./scripts/update-demo-passwords.sh --if-needed
if [[ -f .demo/backend.pid ]]; then
  backend_pid="$(cat .demo/backend.pid)"
  if devctx_demo_owns_backend "$backend_pid"; then
    kill "$backend_pid"
    for attempt in {1..50}; do
      if ! kill -0 "$backend_pid" 2>/dev/null; then break; fi
      sleep 0.1
    done
  fi
  rm .demo/backend.pid
fi
# Detect a listener rather than issuing an HTTP request to an unknown service.
if (exec 3<>/dev/tcp/127.0.0.1/9090) 2>/dev/null; then echo 'Port 9090 is already in use; refusing to replace the service.' >&2; exit 1; fi
source .demo/env
backend_launcher=()
if command -v setsid >/dev/null 2>&1; then backend_launcher=(setsid); fi
nohup "${backend_launcher[@]}" ./bin/devctxd >.demo/backend.log 2>&1 </dev/null &
echo "$!" > .demo/backend.pid
for attempt in {1..30}; do
  if curl --max-time 2 --cacert "$DEVCTX_GATEWAY_CA_FILE" -fsS "$DEVCTX_API/readyz" >/dev/null 2>&1; then
    echo 'HTTPS demo ready. Run: source .demo/env; export PATH="$PWD/bin:$PATH"; devctx login'
    echo 'For all new shells: devctx shell install --shell bash (or zsh/fish).'
    echo 'Development-only accounts: alice / alice, bob / bob-dev-only, admin / admin'
    echo 'Existing registrations are preserved; automatic read-only health checks run for registered clusters.'
    exit 0
  fi
  sleep 1
done
echo 'Backend failed readiness; inspect .demo/backend.log' >&2
exit 1
