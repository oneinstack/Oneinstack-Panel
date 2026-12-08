#!/usr/bin/env bash
# shellcheck disable=SC1091,SC2154
set -Eeuo pipefail
source "$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/common.sh"
require_root
validate_inputs
require_no_pending_transaction
check_host
[[ -f "${state_dir}/installed.json" ]] || die "DOCKER_OWNERSHIP_UNKNOWN."
check_existing_installation maintenance
systemctl start containerd.service docker.socket docker.service
verify_runtime
emit_progress 100 start_completed "Managed Docker started without restarting an already active daemon"
