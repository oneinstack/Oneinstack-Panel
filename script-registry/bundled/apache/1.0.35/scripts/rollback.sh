#!/usr/bin/env bash
set -Eeuo pipefail
source "$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/common.sh"

require_root
validate_inputs
check_host
if [[ -f "${rollback_dir}/configure-only" ]]; then
  apache_restore_configuration_snapshot
  rm -rf -- "${rollback_dir}"
  emit_progress 100 rollback_completed "Restored the Apache configuration and path permissions"
  exit 0
fi
if [[ -f "${rollback_dir}/started" || -f "${rollback_dir}/owned" ]]; then
  apache_restore_snapshot
  emit_progress 100 rollback_completed "Restored the Apache installation snapshot"
  exit 0
fi
if [[ -d "${rollback_dir}" && -n "$(find "${rollback_dir}" -mindepth 1 -print -quit 2>/dev/null)" ]]; then
  die "APACHE_ROLLBACK_INCOMPLETE: an unrecognized Apache rollback snapshot was preserved."
fi
if [[ "${ONEINSTACK_ACTION:-}" == install || "${ONEINSTACK_ACTION:-}" == upgrade ]]; then
  emit_progress 100 rollback_not_required "Apache failed before creating an installation or configuration snapshot"
  exit 0
fi
if [[ ! -f "${state_dir}/installed.json" && ! -e "${install_dir}" && ! -e "${unit_file}" ]]; then
  emit_progress 100 rollback_not_required "No managed Apache installation remains to roll back"
  exit 0
fi
apache_require_owned_installation

mapfile -t backups < <(find "${config_backup_root}" -mindepth 1 -maxdepth 1 -type d -name 'config-*' -print 2>/dev/null | sort -r)
[[ "${#backups[@]}" -gt 0 ]] || die "No Apache installation or configuration rollback point is available."
backup_dir="${backups[0]}"
[[ -f "${backup_dir}/httpd.conf" && -f "${backup_dir}/oneinstack.conf" ]] || die "The latest Apache rollback point is incomplete."
[[ -x "${install_dir}/bin/httpd" && -f "${config_file}" ]] || die "Managed Apache installation is missing."

current_dir="$(mktemp -d "${config_backup_root}/rollback-current-XXXXXX")"
cp -a -- "${config_file}" "${current_dir}/httpd.conf"
cp -a -- "${managed_config_file}" "${current_dir}/oneinstack.conf"
rollback_failure() {
  local status=$?
  trap - ERR INT TERM
  set +e
  restore_main="$(mktemp "${config_file}.restore.XXXXXX")"
  restore_managed="$(mktemp "${managed_config_file}.restore.XXXXXX")"
  cp -p -- "${current_dir}/httpd.conf" "${restore_main}"
  cp -p -- "${current_dir}/oneinstack.conf" "${restore_managed}"
  mv -f -- "${restore_main}" "${config_file}"
  mv -f -- "${restore_managed}" "${managed_config_file}"
  systemctl restart "${service_name}.service" 2>/dev/null || true
  rm -rf -- "${current_dir}"
  exit "${status}"
}
trap 'rollback_failure' ERR
trap 'rollback_failure' INT TERM

restore_main="$(mktemp "${config_file}.rollback.XXXXXX")"
restore_managed="$(mktemp "${managed_config_file}.rollback.XXXXXX")"
cp -p -- "${backup_dir}/httpd.conf" "${restore_main}"
cp -p -- "${backup_dir}/oneinstack.conf" "${restore_managed}"
mv -f -- "${restore_managed}" "${managed_config_file}"
mv -f -- "${restore_main}" "${config_file}"
"${install_dir}/bin/httpd" -t -f "${config_file}"
systemctl restart "${service_name}.service"
apache_wait_service
apache_verify_runtime
apache_port="$(apache_runtime_port)"
php_fpm_socket="$(sed -nE 's/.*proxy:unix:([^|]+)\|fcgi.*/\1/p' "${managed_config_file}" | head -n1)"
web_root="$(sed -nE 's/^[[:space:]]*DocumentRoot[[:space:]]+"([^"]+)\/default".*/\1/p' "${managed_config_file}" | head -n1)"
log_dir="$(sed -nE 's|^[[:space:]]*ErrorLog[[:space:]]+"([^\"]+)/apache-error\.log".*|\1|p' "${managed_config_file}" | head -n1)"
[[ -n "${php_fpm_socket}" ]] || php_fpm_socket="/dev/shm/php-cgi.sock"
[[ -n "${web_root}" ]] || web_root="/data/wwwroot"
[[ -n "${log_dir}" ]] || log_dir="/data/wwwlogs"
apache_persist_install_parameters
apache_write_state
rm -rf -- "${current_dir}"
trap - ERR INT TERM
emit_progress 100 rollback_completed "Restored Apache configuration from $(basename "${backup_dir}")"
