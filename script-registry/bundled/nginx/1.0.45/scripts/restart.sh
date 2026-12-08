#!/usr/bin/env bash
set -Eeuo pipefail
source "$(dirname "$0")/common.sh"
require_root
validate_inputs
[[ -x "${nginx_binary}" ]] || die "Nginx is not installed."
emit_progress 10 service_restarting "正在重启 Nginx"
# Reject an invalid configuration before stopping a working service.
"${nginx_binary}" -t
stop_nginx
if start_nginx; then
  :
else
  start_status=$?
  # Preserve useful diagnostics in the task log without dumping configuration
  # contents or unrelated journal entries. Diagnostics must not mask failure.
  "${nginx_binary}" -t >&2 || true
  if systemd_available; then
    systemctl show "${service_name}.service" \
      --property=LoadState,ActiveState,SubState,Result,ExecMainCode,ExecMainStatus >&2 || true
  fi
  exit "${start_status}"
fi
nginx_is_running || die "Nginx did not become active."
emit_progress 100 service_restarted "Nginx 已重启"
