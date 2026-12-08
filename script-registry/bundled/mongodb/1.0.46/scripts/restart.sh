#!/usr/bin/env bash
set -Eeuo pipefail
source "$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/common.sh"
require_root; validate_inputs; require_no_pending_transaction
managed_installation_present || die "Managed MongoDB installation is unavailable."
emit_progress 10 service_restarting "正在重启 MongoDB"
service_restart
wait_for_mongodb "$(config_scalar net port "${mongodb_port}")" "$(config_scalar net bindIp "${mongodb_bind_ip}")"
emit_progress 100 service_restarted "MongoDB 已重启"
