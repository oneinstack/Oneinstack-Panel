#!/usr/bin/env bash
# shellcheck disable=SC1091,SC2154
set -Eeuo pipefail
source "$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/common.sh"
require_root
validate_inputs
check_host
acquire_action_lock
require_no_pending_transaction
check_engine
check_existing_installation
if [[ "${install_mode}" == offline ]]; then resolve_artifact; fi
emit_progress 100 precheck_completed "Local Docker security SDK and Compose inputs qualified"
