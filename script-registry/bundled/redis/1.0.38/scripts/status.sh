#!/usr/bin/env bash
set -Eeuo pipefail
source "$(dirname "$0")/common.sh"
validate_inputs

read_state() {
  local property="$1" output value
  # systemd 219 supports the Property=value output but has no --value option.
  if output="$(systemctl show "${service_name}" --property="${property}" 2>/dev/null)" &&
     [[ "${output}" == "${property}="* ]]; then
    value="${output#*=}"
    if [[ "${value}" =~ ^[a-z][a-z0-9_-]{0,31}$ ]]; then
      printf '%s' "${value}"
      return
    fi
  fi
  printf '%s' unknown
}

runtime_version=""
if [[ -x "${install_dir}/bin/redis-server" ]]; then
  runtime_version="$("${install_dir}/bin/redis-server" --version 2>&1 | grep -Eo '[0-9]+(\.[0-9]+){1,2}' | head -n1 || true)"
fi

printf 'component=redis\n'
printf 'service=%s\n' "${service_name}"
printf 'load_state=%s\n' "$(read_state LoadState)"
printf 'active_state=%s\n' "$(read_state ActiveState)"
printf 'sub_state=%s\n' "$(read_state SubState)"
printf 'unit_file_state=%s\n' "$(read_state UnitFileState)"
printf 'runtime_version=%s\n' "${runtime_version}"
printf 'can_reload=false\n'
