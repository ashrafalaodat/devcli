#!/usr/bin/env bash
set -euo pipefail
umask 077
bundle_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
# Keep saved installer/environment invocations working during the product rename.
for setting in INSTALL_DIR API ISSUER API_CA_FILE; do
  old="DEVCTL_$setting"; new="DEVCTX_$setting"
  if [[ ! -v "$new" && -v "$old" ]]; then export "$new=${!old}"; fi
done
install_dir="${DEVCTX_INSTALL_DIR:-$HOME/.local/bin}"
shell_kind=''
shell_rc=''
setup_args=()
while [[ $# -gt 0 ]]; do
  case "$1" in
    --api|--issuer|--ca-file|--shell|--rc-file)
      [[ $# -ge 2 ]] || { echo "Missing value for $1" >&2; exit 2; }
      case "$1" in
        --api) export DEVCTX_API="$2" ;;
        --issuer) export DEVCTX_ISSUER="$2" ;;
        --ca-file) export DEVCTX_API_CA_FILE="$2" ;;
        --shell) shell_kind="$2" ;;
        --rc-file) shell_rc="$2" ;;
      esac
      shift 2 ;;
    *) setup_args+=("$1"); shift ;;
  esac
done
[[ -n "${DEVCTX_API:-}" && -n "${DEVCTX_ISSUER:-}" ]] || {
  echo 'Set --api and --issuer (or DEVCTX_API and DEVCTX_ISSUER) to the approved service URLs.' >&2
  exit 2
}
if [[ -n "$shell_rc" && -z "$shell_kind" ]]; then
  echo '--rc-file requires --shell bash, zsh, or fish.' >&2
  exit 2
fi
[[ -f "$bundle_dir/devctx" ]] || { echo 'Extract the complete client archive before running install.sh.' >&2; exit 1; }
mkdir -p -- "$install_dir"
if [[ -L "$install_dir/devctx" || ( -e "$install_dir/devctx" && ! -f "$install_dir/devctx" ) ]]; then
  echo 'The installation target must be a regular file; refusing to replace it.' >&2
  exit 1
fi
install -m 755 "$bundle_dir/devctx" "$install_dir/devctx"
# Existing exec kubeconfigs may still invoke the old command name. Never replace
# a separate existing regular file or another tool's symlink with this alias.
if [[ ! -e "$install_dir/devctl" && ! -L "$install_dir/devctl" ]]; then
  ln -s devctx "$install_dir/devctl"
fi
active_config="$("$install_dir/devctx" setup "${setup_args[@]}")"
if [[ -n "$shell_kind" ]]; then
  shell_args=(shell install --shell "$shell_kind")
  if [[ -n "$shell_rc" ]]; then shell_args+=(--rc-file "$shell_rc"); fi
  "$install_dir/devctx" "${shell_args[@]}" >/dev/null
fi
printf 'Installed helper: %s\nGateway kubeconfig: %s\n' "$install_dir/devctx" "$active_config"
if [[ -n "$shell_kind" ]]; then
  echo 'Open a new shell to load the gateway selection, then run kubectl.'
else
  echo 'For this Bash/Zsh terminal, run:'
  printf 'export KUBECONFIG=%q\n' "$active_config"
fi

echo 'Book your first cluster using devctx start or the web UI. The stable kubeconfig follows your primary selection.'
