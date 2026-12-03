#!/usr/bin/env bash
# Check that password migration cannot execute against an unrelated container.
# Docker is a local test double: this script makes no Docker or network call.
set -euo pipefail
set +x
cd "$(dirname "$0")/.."
umask 077
test_root="$(mktemp -d "${TMPDIR:-/tmp}/devctx-password-guards.XXXXXXXX")"
trap 'rm -rf -- "$test_root"' EXIT
mkdir -p "$test_root/bin"
export DEVCTX_PASSWORD_GUARD_LOG="$test_root/calls"
export DEVCTX_PASSWORD_GUARD_CASE=valid
export DEVCTX_PASSWORD_GUARD_STAGE="$test_root"
cat >"$test_root/bin/docker" <<'DOCKER'
#!/usr/bin/env bash
set -euo pipefail
for option in DOCKER_HOST DOCKER_CONTEXT DOCKER_TLS DOCKER_TLS_VERIFY DOCKER_CERT_PATH; do
  if [[ -v "$option" ]]; then echo 'Inherited Docker selector was not cleared.' >&2; exit 99; fi
done
printf '%s\n' "$*" >>"$DEVCTX_PASSWORD_GUARD_LOG"
[[ "$1" == --host=unix:///var/run/docker.sock ]] || exit 99
shift
case "$1" in
  compose)
    [[ "$DEVCTX_PASSWORD_GUARD_CASE" == missing ]] || printf '%064d\n' 1
    ;;
  inspect)
    case "$DEVCTX_PASSWORD_GUARD_CASE" in
      foreign) echo 'company|keycloak|/company-keycloak-1|devctl-keycloak:26.5.2-demo|true' ;;
      image) echo 'devctl-demo|keycloak|/devctl-demo-keycloak-1|company-keycloak:latest|true' ;;
      stopped) echo 'devctl-demo|keycloak|/devctl-demo-keycloak-1|devctl-keycloak:26.5.2-demo|false' ;;
      *) echo 'devctl-demo|keycloak|/devctl-demo-keycloak-1|devctl-keycloak:26.5.2-demo|true' ;;
    esac
    ;;
  port)
    if [[ "$DEVCTX_PASSWORD_GUARD_CASE" == external ]]; then echo '0.0.0.0:8081'; else echo '127.0.0.1:8081'; fi
    ;;
  exec)
    # Execute the real heredoc against private filesystem/tool stand-ins. No
    # container, identity-provider connection or real credential is involved.
    cat >"$DEVCTX_PASSWORD_GUARD_STAGE/container-input"
    python3 - "$DEVCTX_PASSWORD_GUARD_STAGE" <<'PY'
import pathlib,sys
root=pathlib.Path(sys.argv[1])
source=(root/'container-input').read_text()
source=source.replace('/opt/keycloak/bin/kcadm.sh', str(root/'kcadm'))
source=source.replace('/opt/keycloak/data/h2/.devctl-demo-passwords-v1', str(root/'migration-marker'))
source=source.replace('/opt/keycloak/data/h2/.devctx-demo-brand-v1', str(root/'brand-marker'))
(root/'container-run').write_text(source)
PY
    # docker exec options precede the fixed container command; its final
    # argument is the migration mode passed through to bash -s.
    KC_BOOTSTRAP_ADMIN_USERNAME=bootstrap-admin KC_BOOTSTRAP_ADMIN_PASSWORD=fixture-only \
      /bin/bash "$DEVCTX_PASSWORD_GUARD_STAGE/container-run" "${@: -1}"
    ;;
  *) exit 99 ;;
esac
DOCKER
chmod +x "$test_root/bin/docker"

cat >"$test_root/kcadm" <<'KCADM'
#!/usr/bin/env bash
set -euo pipefail
alice_id=11111111-1111-4111-8111-111111111111
admin_id=22222222-2222-4222-8222-222222222222
if [[ "$1" == config ]]; then
  [[ "$*" == *'--server http://127.0.0.1:8080 --realm master'* ]] || exit 99
  echo login >>"$DEVCTX_PASSWORD_GUARD_STAGE/admin-calls"
elif [[ "$1" == set-password ]]; then
  [[ "$*" == *'-r devctl '* ]] || exit 99
  case "$*" in
    *"--userid $alice_id --new-password alice"*) echo alice >>"$DEVCTX_PASSWORD_GUARD_STAGE/password-resets" ;;
    *"--userid $admin_id --new-password admin"*) echo admin >>"$DEVCTX_PASSWORD_GUARD_STAGE/password-resets" ;;
    *) echo 'Unexpected account/password was reset.' >&2; exit 99 ;;
  esac
elif [[ "$1" == get && "$2" == realms/devctl ]]; then
  echo '{"id":"stable-realm-id","realm":"devctl"}'
elif [[ "$1" == get && "$2" == clients ]]; then
  case "$*" in
    *clientId=devctl-api*) echo '33333333-3333-4333-8333-333333333333,devctl-api' ;;
    *clientId=devctl-cli*) echo '44444444-4444-4444-8444-444444444444,devctl-cli' ;;
    *clientId=devctl-web*) echo '55555555-5555-4555-8555-555555555555,devctl-web' ;;
    *) exit 99 ;;
  esac
elif [[ "$1" == get && "$2" == clients/* ]]; then
  printf '{"id":"%s","protocol":"openid-connect","protocolMappers":[{"id":"stable-mapper","config":{"included.client.audience":"devctl-api"}}]}\n' "${2#clients/}"
elif [[ "$1" == update ]]; then
  case "$2|${*:3}" in
    'realms/devctl|-s displayName=devctx — Development context --config '*) echo realm >>"$DEVCTX_PASSWORD_GUARD_STAGE/brand-updates" ;;
    'clients/33333333-3333-4333-8333-333333333333|-r devctl -s name=devctx API --config '*) echo api >>"$DEVCTX_PASSWORD_GUARD_STAGE/brand-updates" ;;
    'clients/44444444-4444-4444-8444-444444444444|-r devctl -s name=devctx CLI --config '*) echo cli >>"$DEVCTX_PASSWORD_GUARD_STAGE/brand-updates" ;;
    'clients/55555555-5555-4555-8555-555555555555|-r devctl -s name=devctx browser --config '*) echo web >>"$DEVCTX_PASSWORD_GUARD_STAGE/brand-updates" ;;
    *) echo 'Brand migration attempted an unexpected identity/configuration update.' >&2; exit 99 ;;
  esac
elif [[ "$1" == get && "$2" == users ]]; then
  if [[ "$*" == *username=alice* ]]; then echo "$alice_id,alice";
  elif [[ "$*" == *username=admin* ]]; then echo "$admin_id,admin";
  else exit 99; fi
elif [[ "$1" == get && "$2" == users/*/groups ]]; then
  echo '[{"id":"group-id","path":"/existing-group"}]'
elif [[ "$1" == get && "$2" == "users/$alice_id" ]]; then
  echo '{"id":"11111111-1111-4111-8111-111111111111","username":"alice","email":"alice@example.test","enabled":true}'
elif [[ "$1" == get && "$2" == "users/$admin_id" ]]; then
  echo '{"id":"22222222-2222-4222-8222-222222222222","username":"admin","email":"admin@example.test","enabled":true}'
else exit 99; fi
KCADM
chmod +x "$test_root/kcadm"

for test_case in missing foreign image stopped external; do
  export DEVCTX_PASSWORD_GUARD_CASE="$test_case"
  : >"$DEVCTX_PASSWORD_GUARD_LOG"
  if PATH="$test_root/bin:$PATH" DOCKER_HOST=tcp://unapproved.invalid:2375 DOCKER_CONTEXT=foreign \
    ./scripts/update-demo-passwords.sh --reset >"$test_root/output" 2>&1; then
    echo "Password guard accepted unsafe fixture: $test_case" >&2
    exit 1
  fi
  if rg -q -- '--host=unix:///var/run/docker.sock exec' "$DEVCTX_PASSWORD_GUARD_LOG"; then
    echo "Password guard executed unsafe fixture: $test_case" >&2
    exit 1
  fi
done

export DEVCTX_PASSWORD_GUARD_CASE=valid
: >"$DEVCTX_PASSWORD_GUARD_LOG"
# Branding-only upgrades change no passwords or identity identifiers.
PATH="$test_root/bin:$PATH" ./scripts/update-demo-passwords.sh --brand-only >"$test_root/output" 2>&1
[[ ! -e "$test_root/password-resets" && ! -e "$test_root/migration-marker" ]]
[[ "$(cat "$test_root/brand-updates")" == $'realm\napi\ncli\nweb' ]]
[[ "$(stat -c '%a' "$test_root/brand-marker")" == 600 ]]
cp "$test_root/brand-updates" "$test_root/brand-before-repeat"
cp "$test_root/admin-calls" "$test_root/brand-admin-before-repeat"
PATH="$test_root/bin:$PATH" ./scripts/update-demo-passwords.sh --brand-only >"$test_root/output" 2>&1
cmp -s "$test_root/brand-updates" "$test_root/brand-before-repeat"
cmp -s "$test_root/admin-calls" "$test_root/brand-admin-before-repeat"
PATH="$test_root/bin:$PATH" DOCKER_HOST=tcp://unapproved.invalid:2375 DOCKER_CONTEXT=foreign \
  ./scripts/update-demo-passwords.sh --if-needed >"$test_root/output" 2>&1
rg -q -- '--host=unix:///var/run/docker.sock exec' "$DEVCTX_PASSWORD_GUARD_LOG"
[[ "$(cat "$test_root/password-resets")" == $'alice\nadmin' ]]
[[ "$(stat -c '%a' "$test_root/migration-marker")" == 600 ]]
cp "$test_root/password-resets" "$test_root/resets-before-repeat"
cp "$test_root/admin-calls" "$test_root/admin-before-repeat"
PATH="$test_root/bin:$PATH" ./scripts/update-demo-passwords.sh --if-needed >"$test_root/output" 2>&1
cmp -s "$test_root/password-resets" "$test_root/resets-before-repeat"
cmp -s "$test_root/admin-calls" "$test_root/admin-before-repeat"
PATH="$test_root/bin:$PATH" ./scripts/update-demo-passwords.sh --reset >"$test_root/output" 2>&1
[[ "$(cat "$test_root/password-resets")" == $'alice\nadmin\nalice\nadmin' ]]
printf '%s\n' 'Local demo password ownership/loopback guards, preserved identities and one-time migration passed without Docker or network access.'
