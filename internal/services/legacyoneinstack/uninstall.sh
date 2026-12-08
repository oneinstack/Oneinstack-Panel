#!/usr/bin/env bash
set -Eeuo pipefail

# This compatibility action only receives server-verified ownership metadata.
# Archive by rename on the installation filesystem; never delete user data.
[[ "${LEGACY_DATA_POLICY:-preserve}" == preserve ]] || exit 64
[[ "${LEGACY_MISSING:-false}" != true ]] || exit 0
[[ "${LEGACY_SERVICE:?}" =~ ^[a-zA-Z0-9][a-zA-Z0-9._@-]*$ ]] || exit 64
[[ "${ONEINSTACK_TASK_ID:?}" =~ ^[a-zA-Z0-9-]+$ ]] || exit 64
install_dir="${LEGACY_INSTALL_DIR:?}"
unit_file="${LEGACY_UNIT_FILE:?}"
archive_root="${install_dir}.oneinstack-removed"
archive="${archive_root}/${ONEINSTACK_TASK_ID}"
[[ -d "$install_dir" && ! -L "$install_dir" && -f "$unit_file" && ! -L "$unit_file" ]] || exit 65
[[ ! -L "$archive_root" && ! -e "$archive" ]] || exit 65
was_active=false
was_enabled=false
systemctl is-active --quiet "${LEGACY_SERVICE}.service" && was_active=true
systemctl is-enabled --quiet "${LEGACY_SERVICE}.service" && was_enabled=true
rollback_progress() {
  [[ "${ONEINSTACK_PROGRESS_FD:-}" =~ ^[0-9]+$ ]] || return 0
  printf '{"type":"progress","percent":%s,"code":"%s","message":"%s"}\n' "$3" "$1" "$2" 1>&"${ONEINSTACK_PROGRESS_FD}" 2>/dev/null || true
}
rollback() {
  local rc="${1:-$?}"
  local restored=true
  trap - ERR INT TERM
  rollback_progress legacy_uninstall_rollback_started '卸载失败，正在恢复接管组件' 0
  if [[ -e "$archive/install" ]]; then
    if [[ -e "$install_dir" || -L "$install_dir" ]] || ! mv -- "$archive/install" "$install_dir"; then restored=false; fi
  fi
  if [[ -e "$archive/service" ]]; then
    if [[ -e "$unit_file" || -L "$unit_file" ]] || ! mv -- "$archive/service" "$unit_file"; then restored=false; fi
  fi
  if ! systemctl daemon-reload; then restored=false; fi
  if [[ "$restored" == true ]]; then
    if [[ "$was_enabled" == true ]] && ! systemctl enable "${LEGACY_SERVICE}.service"; then restored=false; fi
    if [[ "$was_active" == true ]] && ! systemctl start "${LEGACY_SERVICE}.service"; then restored=false; fi
  fi
  if [[ "$restored" != true ]]; then
    rollback_progress legacy_uninstall_rollback_failed '接管组件回滚未完成，需要人工核对归档和原目录' 100
    printf 'ERROR_CODE=RECOVERY_REQUIRED\n' >&2
    printf 'error: Automatic recovery is incomplete. Preserve %s and reconcile the original paths and service manually.\n' "$archive" >&2
  else
    rollback_progress legacy_uninstall_rollback_completed '接管组件文件和服务状态已恢复' 100
  fi
  exit "$rc"
}
trap rollback ERR
trap 'rollback 130' INT
trap 'rollback 143' TERM
install -d -m 0700 -- "$archive_root" "$archive"
systemctl stop "${LEGACY_SERVICE}.service"
if systemctl is-active --quiet "${LEGACY_SERVICE}.service"; then
  echo 'Service is still active; refusing to archive its files.' >&2
  false
fi
systemctl disable "${LEGACY_SERVICE}.service"
mv -- "$unit_file" "$archive/service"
mv -- "$install_dir" "$archive/install"
systemctl daemon-reload
[[ ! -e "$install_dir" && ! -e "$unit_file" ]]
trap - ERR INT TERM
printf '卸载完成，原程序和配置保留在 %s；外部网站、日志和数据库数据保持原位。\n' "$archive"
