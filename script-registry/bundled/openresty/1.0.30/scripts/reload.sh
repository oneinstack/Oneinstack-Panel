#!/usr/bin/env bash
# shellcheck source=common.sh
set -Eeuo pipefail
source "$(dirname "$0")/common.sh"
require_root
validate_inputs
runtime_binary="$(openresty_runtime_binary || true)"
[[ -n "${runtime_binary}" ]] || die "OpenResty is not installed."

report_reload_failure() {
  local message="$1" unit property value pid="" pid_state="unreadable"
  echo "ERROR: ${message}" >&2
  if systemd_available; then
    for unit in "${service_name}.service" "${legacy_service_name}.service"; do
      for property in LoadState ActiveState SubState Result; do
        value="$(systemctl_property_value "${unit}" "${property}")"
        [[ "${value}" =~ ^[a-zA-Z0-9_-]{1,64}$ ]] || value="unknown"
        printf 'OpenResty reload diagnostic: unit=%s %s=%s\n' "${unit}" "${property}" "${value}" >&2
      done
    done
    if legacy_openresty_service_matches; then value=true; else value=false; fi
    printf 'OpenResty reload diagnostic: legacy_binary_matches=%s\n' "${value}" >&2
  else
    echo "OpenResty reload diagnostic: systemd=unavailable" >&2
  fi
  if [[ -r "${openresty_pid_file}" ]]; then
    read -r pid <"${openresty_pid_file}" || true
    pid_state="invalid"
    if [[ "${pid}" =~ ^[1-9][0-9]*$ ]]; then
      if kill -0 "${pid}" 2>/dev/null; then pid_state="live"; else pid_state="not_live"; fi
    fi
  fi
  printf 'OpenResty reload diagnostic: pid_probe=%s (liveness does not establish process ownership)\n' "${pid_state}" >&2
  exit 1
}

openresty_is_running || report_reload_failure "OpenResty is not running."
emit_progress 10 service_reloading "正在平滑重载 OpenResty"
"${runtime_binary}" -t -p "${install_dir}/nginx/" -c "$(openresty_main_config)"
reload_openresty
openresty_is_running || report_reload_failure "OpenResty did not remain active."
emit_progress 100 service_reloaded "OpenResty 已平滑重载"
