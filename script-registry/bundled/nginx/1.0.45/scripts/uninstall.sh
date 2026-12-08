#!/usr/bin/env bash
set -Eeuo pipefail
source "$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/common.sh"
require_root; validate_inputs
[[ -f "${state_dir}/version" ]] ||
  die "Managed Nginx state is missing; refusing to remove unowned resources."
data_policy="${UNINSTALL_DATA_POLICY:-preserve}"
confirm_delete="${UNINSTALL_CONFIRM_DATA_DELETION:-false}"
case "${data_policy}" in
  preserve) ;;
  delete)
    [[ "${confirm_delete}" == "true" ]] || die "Deleting Nginx component state requires explicit confirmation."
    ;;
  *) die "UNINSTALL_DATA_POLICY must be preserve or delete." ;;
esac
for required_tool in perl find sort cmp sha256sum; do require_command "${required_tool}"; done
nginx_security_preflight
nginx_security_cutover_filesystems "${install_dir}"
if nginx_is_running; then nginx_security_live; fi
nginx_security_trap
if [[ "${data_policy}" == "preserve" ]]; then
  nginx_security_protected_ancestors "${web_server_migration_root}"
  snapshot_managed_nginx_config
fi
prepare_rollback
if [[ -e "${unit_file}.d" || -L "${unit_file}.d" ]]; then cp -a -- "${unit_file}.d" "${rollback_dir}/nginx.service.d"; fi
if systemd_available; then systemctl disable "${service_name}.service"; fi
rm -f -- "${unit_file}"
rm -rf -- "${unit_file}.d"
systemd_available && systemctl daemon-reload
rm -f -- "${state_dir}/version" "${state_dir}/pending-version"
if [[ "${data_policy}" == "delete" ]]; then
  nginx_security_after
  # The actual runtime is stopped and all owned controls are snapshotted. The
  # final deletion is authorized above; website/log roots remain disjoint.
  remove_managed_path_acl_entries "${managed_path_acl_file}" || echo 'WARNING: preserved externally changed path ACL records.' >&2
  remove_managed_php_socket_members "${managed_php_socket_members_file}" || echo 'WARNING: preserved externally changed PHP socket group state.' >&2
  rm -rf -- "${state_dir}"
  echo "Nginx removed. Website root ${web_root} and log directory ${log_dir} were preserved."
else
  install -d -m 0700 -- "${state_dir}/removed"
  removed_dir="$(mktemp -d "${state_dir}/removed/preserved-XXXXXXXX")"
  printf '%s\n' preserve-uninstall-v1 >"${rollback_dir}/removal-kind"
  nginx_security_removal_paths >"${rollback_dir}/removal-paths"
  pointer="$(mktemp "${state_dir}/.removed-current.XXXXXXXX")"
  printf '%s\n' "$(basename -- "${removed_dir}")" >"${pointer}"
  chmod 0600 "${pointer}"
  mv -f -- "${pointer}" "${state_dir}/removed-current"
  nginx_security_after
  nginx_security_removed_digest "${rollback_dir}" >"${rollback_dir}/removed-integrity-sha256"
  nginx_security_atomic_move "${rollback_dir}" "${removed_dir}/snapshot"
  # Permissions are retired only after the owned removal snapshot is durable.
  # A later reinstall records fresh ACL/group grants rather than replaying old
  # records over administrator changes outside the component prefix.
  remove_managed_path_acl_entries "${managed_path_acl_file}" || echo 'WARNING: preserved externally changed path ACL records.' >&2
  remove_managed_php_socket_members "${managed_php_socket_members_file}" || echo 'WARNING: preserved externally changed PHP socket group state.' >&2
  rm -f -- "${managed_path_acl_file}" "${managed_php_socket_members_file}"
  echo "Nginx removed. Website data and virtual-host configuration were preserved in ${removed_dir}."
fi
