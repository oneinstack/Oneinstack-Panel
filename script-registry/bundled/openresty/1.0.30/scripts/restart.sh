#!/usr/bin/env bash
# shellcheck source=common.sh
set -Eeuo pipefail
source "$(dirname "$0")/common.sh"
require_root
validate_inputs
runtime_binary="$(openresty_runtime_binary || true)"
[[ -n "${runtime_binary}" ]] || die "OpenResty is not installed."
emit_progress 10 service_restarting "正在重启 OpenResty"
# Reject an invalid configuration before stopping a working service.
"${openresty_binary}" -t
stop_openresty
if start_openresty; then
  :
else
  start_status=$?
  # Preserve useful diagnostics in the task log without dumping configuration
  # contents or unrelated journal entries. Diagnostics must not mask failure.
  "${openresty_binary}" -t >&2 || true
  if systemd_available; then
    systemctl show "${service_name}.service" \
      --property=LoadState,ActiveState,SubState,Result,ExecMainCode,ExecMainStatus >&2 || true
  fi
  exit "${start_status}"
fi
openresty_is_running || die "OpenResty did not become active."
emit_progress 100 service_restarted "OpenResty 已重启"
