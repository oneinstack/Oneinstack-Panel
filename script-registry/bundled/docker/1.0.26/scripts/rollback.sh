#!/usr/bin/env bash
# shellcheck disable=SC1091,SC2154
set -Eeuo pipefail
source "$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/common.sh"
require_root
validate_inputs
# A committed task has no recovery point; a late rollback cannot alter live files.
if [[ ! -e "${migration_dir}" && ! -L "${migration_dir}" && ! -e "${pending_file}" ]]; then
  emit_progress 100 rollback_skipped "No pending Docker recovery; host runtime left unchanged"
  exit 0
fi
require_command systemctl
restore_existing || die "DOCKER_RECOVERY_FAILED: retry the original task after correcting the service stop/start failure; recovery metadata is retained."
emit_progress 100 rollback_completed "Original Docker control plane and running-container state restored without copying or reverting data"
