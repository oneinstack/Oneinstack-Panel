#!/usr/bin/env bash
# shellcheck disable=SC1091,SC2154
set -Eeuo pipefail
source "$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/common.sh"
require_root
validate_inputs
if [[ -e "${migration_dir}" || -L "${migration_dir}" ]]; then validate_recovery_owner "${migration_dir}"; fi
if [[ -e "${pending_file}" && ! -f "${migration_dir}/metadata-ready" ]]; then die "DOCKER_RECOVERY_INCOMPLETE: installation is still preparing."; fi
check_host
require_command jq
verify_runtime
write_state
commit_migration
emit_progress 100 verify_completed "Pinned Docker security runtime verified and owned recovery point consumed"
