#!/usr/bin/env bash
# Exercise install/package compatibility without login, Docker or network access.
set -euo pipefail
set +x
cd "$(dirname "$0")/.."
umask 077
test_root="$(mktemp -d "${TMPDIR:-/tmp}/devctx-install.XXXXXXXX")"
trap 'rm -rf -- "$test_root"' EXIT
mkdir -p "$test_root/bundle" "$test_root/old install" "$test_root/new install"
cp scripts/install-client.sh "$test_root/bundle/install.sh"
cat >"$test_root/bundle/devctx" <<'HELPER'
#!/usr/bin/env bash
set -euo pipefail
[[ "$DEVCTX_API" == https://gateway.example.test && "$DEVCTX_ISSUER" == https://issuer.example.test ]]
if [[ "$1" == setup ]]; then printf '%s\n' "$DEVCTX_INSTALL_FIXTURE/config";
elif [[ "$1" == shell ]]; then printf '%s\n' "$*" >"$DEVCTX_INSTALL_FIXTURE/shell-args";
else exit 99; fi
HELPER
chmod +x "$test_root/bundle/devctx"
installer=(env -u DEVCTX_API -u DEVCTX_ISSUER -u DEVCTX_API_CA_FILE -u DEVCTX_INSTALL_DIR
  DEVCTL_API=https://gateway.example.test DEVCTL_ISSUER=https://issuer.example.test
  "DEVCTX_INSTALL_FIXTURE=$test_root" bash "$test_root/bundle/install.sh")
DEVCTL_INSTALL_DIR="$test_root/old install" "${installer[@]}" --shell bash --rc-file "$test_root/shell rc" >"$test_root/output"
[[ -x "$test_root/old install/devctx" && "$(readlink "$test_root/old install/devctl")" == devctx ]]
[[ "$(cat "$test_root/shell-args")" == "shell install --shell bash --rc-file $test_root/shell rc" ]]
grep -Fq "$test_root/old install/devctx" "$test_root/output"

# Installing devctx must not overwrite an existing distinct legacy command.
printf '%s\n' 'existing unrelated legacy executable' >"$test_root/new install/devctl"
cp "$test_root/new install/devctl" "$test_root/legacy-before"
DEVCTL_INSTALL_DIR="$test_root/new install" "${installer[@]}" >"$test_root/output"
cmp "$test_root/new install/devctl" "$test_root/legacy-before"
[[ -x "$test_root/new install/devctx" ]]

# Canonical install-directory choice overrides the legacy alias.
env -u DEVCTX_API -u DEVCTX_ISSUER -u DEVCTX_API_CA_FILE \
  DEVCTL_API=https://gateway.example.test DEVCTL_ISSUER=https://issuer.example.test \
  "DEVCTL_INSTALL_DIR=$test_root/must-not-create" "DEVCTX_INSTALL_DIR=$test_root/canonical" \
  "DEVCTX_INSTALL_FIXTURE=$test_root" bash "$test_root/bundle/install.sh" >"$test_root/output"
[[ -x "$test_root/canonical/devctx" && ! -e "$test_root/must-not-create" ]]

# A caller cannot silently replace a symlink at the canonical executable path.
mkdir "$test_root/unsafe"
ln -s "$test_root/bundle/devctx" "$test_root/unsafe/devctx"
if DEVCTL_INSTALL_DIR="$test_root/unsafe" "${installer[@]}" >"$test_root/output" 2>&1; then
  echo 'Installer replaced a symlink target.' >&2; exit 1
fi
[[ "$(readlink "$test_root/unsafe/devctx")" == "$test_root/bundle/devctx" ]]

# The archive itself supports both invocation names, even without installation.
mkdir -p "$test_root/project/bin" "$test_root/project/scripts" "$test_root/extracted"
cp "$test_root/bundle/devctx" "$test_root/project/bin/devctx"
cp scripts/package-client.sh scripts/install-client.sh "$test_root/project/scripts/"
archive="$(cd "$test_root/project" && ./scripts/package-client.sh)"
[[ "$(basename "$archive")" == devctx-client-*.tar.gz ]]
[[ "$(tar -tzf "$archive")" == $'devctx\ndevctl\ninstall.sh' ]]
tar -xzf "$archive" -C "$test_root/extracted"
[[ -x "$test_root/extracted/devctx" && "$(readlink "$test_root/extracted/devctl")" == devctx ]]
printf '%s\n' 'Client installer/package legacy environment, aliases, ownership and canonical precedence regressions passed.'
