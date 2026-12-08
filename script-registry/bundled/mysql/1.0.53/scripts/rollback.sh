#!/usr/bin/env bash
set -Eeuo pipefail
source "$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/common.sh"
require_root; validate_inputs
mysql_action_lock
restore_rollback
echo "MySQL rollback completed. Existing database data was not rewritten."
