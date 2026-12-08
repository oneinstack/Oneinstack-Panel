#!/usr/bin/env bash
# shellcheck disable=SC1091,SC2154
set -Eeuo pipefail
source "$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/common.sh"
require_root
validate_inputs
require_command systemctl
require_no_pending_transaction
check_host
[[ -f "${state_dir}/installed.json" ]] || die "DOCKER_OWNERSHIP_UNKNOWN."
check_existing_installation maintenance

stop_runtime_units || die "DOCKER_STOP_FAILED: a managed unit is still active."

for unit in docker.service docker.socket containerd.service; do
  if systemctl is-active --quiet "${unit}" 2>/dev/null; then
    die "Docker unit remains active: ${unit}"
  fi
done

emit_progress 100 stop_completed "Docker Engine stopped"
