#!/usr/bin/env bash
# shellcheck disable=SC1091,SC2154
set -Eeuo pipefail
source "$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/common.sh"
require_root
validate_inputs
check_host
acquire_action_lock
if [[ -e "${pending_file}" || -e "${migration_dir}" ]]; then restore_previous; else emit_progress 100 rollback_not_required "No owned unfinished task; committed plugin unchanged"; fi
