#!/usr/bin/env bash
# shellcheck disable=SC1091,SC2154,SC2034
set -Eeuo pipefail
# shellcheck source=components/development/nodejs/scripts/common.sh
source "$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/common.sh"

require_root
check_common_commands
validate_inputs
detect_host
select_artifact
[[ ! -f "${state_file}" ]] || load_managed_install_dir
validate_managed_path "${install_dir}" INSTALL_DIR
if [[ "${install_mode}" == offline ]]; then
  artifact="$(offline_artifact_path)"
  verify_artifact
fi
verify_installed || die "Node.js ${software_version} installation verification failed."
if [[ -d "${transaction_pending}" && -n "${ONEINSTACK_TASK_ID:-}" ]]; then commit_transaction; fi
emit_progress 100 verify_completed "Node.js ${software_version} and npm 10.9.9 verified"
