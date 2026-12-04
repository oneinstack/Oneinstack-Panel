#!/usr/bin/env bash
set -Eeuo pipefail
source "$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/common.sh"
require_root
validate_inputs
check_redis_transaction_owner
if [[ -f "${rollback_dir}/committed" ]]; then
  echo "Redis transaction is committed; the healthy runtime and data were preserved."
  exit 0
fi
restore_rollback
rm -f -- "${state_dir}/pending-version"
rm -f -- "${state_dir}/pending-source-sha256" "${state_dir}/pending-install-mode"
rm -rf -- "${rollback_dir}"
echo "Redis rollback completed; the previous runtime and upgrade data snapshot were restored when available."
