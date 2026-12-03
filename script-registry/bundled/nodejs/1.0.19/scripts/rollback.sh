#!/usr/bin/env bash
# shellcheck disable=SC1091,SC2154,SC2034
set -Eeuo pipefail
# shellcheck source=components/development/nodejs/scripts/common.sh
source "$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/common.sh"

require_root
check_common_commands
validate_managed_path "${state_root}" ONEINSTACK_COMPONENT_STATE
if [[ ! -e "${transaction_pending}" && ! -L "${transaction_pending}" ]]; then
  emit_progress 100 rollback_completed "No pending Node.js transaction; committed runtime preserved"
  exit 0
fi
load_pending_transaction
rollback_transaction || die "Node.js recovery incomplete; recovery artifacts preserved."
