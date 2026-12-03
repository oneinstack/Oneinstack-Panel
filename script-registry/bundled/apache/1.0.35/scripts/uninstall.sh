#!/usr/bin/env bash
set -Eeuo pipefail
source "$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/common.sh"

require_root
validate_inputs
check_host
apache_require_owned_installation
if [[ "${uninstall_data_policy}" == delete && "${uninstall_confirm_data_deletion}" != true ]]; then
  die "UNINSTALL_CONFIRM_DATA_DELETION=true is required when UNINSTALL_DATA_POLICY=delete."
fi

emit_progress 15 config_snapshot "Preserving Apache configuration before uninstall"
install -d -m 0750 -- "${config_backup_root}"
removed_dir="${state_dir}/removed/$(date -u +%Y%m%dT%H%M%SZ)"
install -d -m 0750 -- "${removed_dir}"
if [[ -f "${config_file}" && -f "${managed_config_file}" ]]; then
  backup_dir="$(mktemp -d "${config_backup_root}/uninstall-$(date -u +%Y%m%dT%H%M%SZ)-XXXXXX")"
  cp -a -- "${config_file}" "${backup_dir}/httpd.conf"
  cp -a -- "${managed_config_file}" "${backup_dir}/oneinstack.conf"
fi

apache_stop_target_processes
apache_remove_managed_acl
systemctl disable "${service_name}.service" 2>/dev/null || true
apache_remove_vhost_include
apache_remove_managed_include
if [[ "${uninstall_data_policy}" == preserve ]]; then
  [[ ! -e "${unit_file}" ]] || mv -- "${unit_file}" "${removed_dir}/oneinstack-httpd.service"
else
  rm -f -- "${unit_file}"
fi
systemctl daemon-reload
systemctl reset-failed "${service_name}.service" 2>/dev/null || true
if [[ "${uninstall_data_policy}" == preserve ]]; then
  for init_script in /etc/init.d/httpd /etc/init.d/apache2 /etc/init.d/apache; do
    if [[ -f "${init_script}" ]] && grep -Fq -- "${install_dir}" "${init_script}"; then
      mv -- "${init_script}" "${removed_dir}/$(basename -- "${init_script}")"
    fi
  done
  [[ ! -e "${install_dir}" ]] || mv -- "${install_dir}" "${removed_dir}/install"
  [[ ! -e "${state_dir}/installed.json" ]] || mv -- "${state_dir}/installed.json" "${removed_dir}/installed.json"
  [[ ! -e "${install_parameters_file}" ]] || mv -- "${install_parameters_file}" "${removed_dir}/install-parameters"
else
  remove_managed_apache_init_scripts
  rm -rf -- "${install_dir}"
  rm -f -- "${state_dir}/installed.json" "${install_parameters_file}"
fi

# /data/wwwroot, /data/wwwlogs, phpMyAdmin, and Panel vhost files are shared
# or externally owned data and are intentionally preserved for both policies.
if [[ "${uninstall_data_policy}" == delete ]]; then
  rm -rf -- "${state_dir}"
  emit_progress 100 uninstall_completed "${component_name} managed files removed; shared website data preserved"
else
  emit_progress 100 uninstall_completed "${component_name} removed; Apache files preserved in ${removed_dir} and shared website data preserved"
fi
