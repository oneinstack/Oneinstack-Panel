#!/usr/bin/env bash
set -Eeuo pipefail
source "$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/common.sh"
require_root; validate_inputs
mysql_action_lock
mysql_assert_pending_unchanged
[[ ! -d "${rollback_dir}" ]] || die "MYSQL_RECOVERY_PENDING: Complete the pending task before uninstalling."
[[ -f "${state_dir}/version" ]] || die "MYSQL_RUNTIME_UNOWNED: Managed installation state is missing."
data_policy="${DATA_POLICY:-${MYSQL_DATA_POLICY:-preserve}}"
delete_confirm="${DELETE_DATA_CONFIRM:-${MYSQL_DELETE_DATA_CONFIRM:-false}}"
[[ "${data_policy}" == preserve || "${data_policy}" == delete ]] || die "DATA_POLICY must be preserve or delete."
if [[ "${data_policy}" == delete ]]; then
  [[ "${delete_confirm}" == true ]] || die "DATA_POLICY=delete requires DELETE_DATA_CONFIRM=true."
  die "MYSQL_DELETE_UNQUALIFIED: This candidate preserves database data; verified destructive removal is not available yet."
fi
archive_retention_days="${ARTIFACT_RETENTION_DAYS:-0}"
archive_retention_confirmed="${ARTIFACT_RETENTION_CONFIRMED:-false}"
[[ "${archive_retention_days}" == 0 || "${archive_retention_days}" == 30 ]] || die "ARTIFACT_RETENTION_DAYS must be 0 or 30."
[[ "${archive_retention_days}" != 30 || "${archive_retention_confirmed}" == true ]] || die "Archive retention requires explicit confirmation."
mysql_task_identity >/dev/null
mysql_assert_unit_ownership
mysql_assert_effective_paths
mysql_record_runtime_identity
recovery_log="$(mktemp "${state_dir}/.uninstall-recovery.XXXXXX")"
success=false
finish_uninstall() {
  local status="$?"
  trap - EXIT INT TERM
  if [[ "${success}" != true && -d "${rollback_dir}" ]]; then
    if ! (restore_rollback) >>"${recovery_log}" 2>&1; then
      printf 'ERROR: MYSQL_UNINSTALL_RECOVERY_PENDING: Preserve the original task recovery point and review the interrupted uninstall.\n' >&2
    fi
  fi
  exit "${status}"
}
trap finish_uninstall EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
prepare_rollback
# No database/log directories or their required ACLs are removed for preserve.
while IFS= read -r -d '' control; do
  [[ ! -e "${control}" && ! -L "${control}" ]] || rm -f -- "${control}"
  mysql_record_pending
done <"${rollback_dir}/extra-control-paths"
for control in "${config_file}" "${unit_file}" "${unit_file}.d"; do
  if [[ -e "${control}" || -L "${control}" ]]; then
    mysql_assert_no_mount_tree "${control}"
    rm -rf --one-file-system -- "${control}"
    mysql_record_pending
  fi
done
rm -f -- "${state_dir}/version" "${state_dir}/patch-version" "${state_dir}/managed-clients"
mysql_record_pending
timeout 15 systemctl daemon-reload || die "MYSQL_SERVICE_STATE_UNAVAILABLE: Cannot reload the removed service definition."
mysql_record_pending
[[ "$(mysql_systemd_property mysql.service MainPID)" == 0 ]] || die "MYSQL_SERVICE_STOP_FAILED: Preserve the running service and recovery point."
mysql_complete_preserved_uninstall
success=true
emit_progress 100 uninstall_completed "MySQL 程序已卸载，数据库及配置恢复点已保留"
echo 'MySQL removed; managed database and logs were preserved.'
