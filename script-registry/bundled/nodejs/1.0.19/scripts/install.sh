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
[[ ! -e "${transaction_pending}" && ! -L "${transaction_pending}" ]] || die "NODEJS_RECOVERY_PENDING: verify or roll back the pending transaction before retrying."
if [[ -f "${state_file}" ]]; then
  load_managed_install_dir
  validate_managed_path "${install_dir}" INSTALL_DIR
  if verify_installed; then
    emit_progress 100 already_installed "Node.js ${software_version} is already installed"
    exit 0
  fi
fi
check_entrypoint_conflicts
install -d -m 0755 -- "$(dirname -- "${install_dir}")"
emit_progress 15 dependencies "Preparing Node.js runtime dependencies"
install_runtime_dependencies
trap cleanup_transaction EXIT
prepare_transaction
resolve_artifact
install -d -m 0755 -- "${stage_dir}"
emit_progress 35 extract_binary "Extracting the verified official Node.js runtime"
tar -xJf "${artifact}" --strip-components=1 -C "${stage_dir}"
preserve_global_packages
verify_runtime_dir "${stage_dir}" || die "Staged Node.js runtime verification failed."
stat -c '%d:%i' -- "${stage_dir}" >"${transaction_dir}/new-identity"
emit_progress 85 activate_runtime "Activating Node.js while retaining the recovery point"
mv -- "${stage_dir}" "${install_dir}"
stage_dir=""
configure_entrypoints
verify_installed || die "Activated Node.js runtime verification failed."
write_state
: >"${transaction_dir}/ready"
if [[ -z "${ONEINSTACK_TASK_ID:-}" ]]; then commit_transaction; fi
emit_progress 100 install_completed "Node.js ${software_version} installed; task recovery point is retained until verify"
