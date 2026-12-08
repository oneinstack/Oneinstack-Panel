#!/usr/bin/env bash
set -Eeuo pipefail
# shellcheck source=common.sh
source "$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/common.sh"

require_root
detect_host
if centos7_eol_runtime_profile; then
  # shellcheck source=container.sh
  source "${script_dir}/container.sh"
  container_install
  exit 0
fi
validate_inputs
validate_mandatory_access_prerequisites
if [[ "${install_mode}" == offline ]]; then
  security_require_offline_updates_paused
  validate_offline_bundle
fi
security_validate_repository_candidate
if is_managed; then
  security_native_upgrade
  exit 0
fi

if [[ ! -d "${migration_dir}" && ! -d "${external_dir}" ]] && find_existing >/dev/null; then
  snapshot_existing
fi
security_point_begin fresh-native
trap security_install_exit EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
: >"${runtime_acl_transaction_file}"
: >"${security_point}/mutations-started"

emit_progress 15 packages.installing '正在安装与当前系统 profile 匹配的 ClamAV 原生包'
install_packages
resolve_runtime_identity
security_validate_runtime
disable_native_units
install -d -m 0750 -- "${state_dir}" "${config_dir}" "${data_dir}" "${log_dir}"
update_mode=auto
[[ "${install_mode}" == center ]] || update_mode=manual
write_settings "${settings_file}" "${update_mode}" 12 database.clamav.net 10 100 400 100 16 10000 no
write_clamd_config "${clamd_config}" "${socket_path}" 10 100 400 100 16 10000 no
write_freshclam_config "${freshclam_config}" 12 database.clamav.net
configure_runtime_permissions
validate_freshclam_config
write_systemd_units "${update_mode}" 12

if [[ "${install_mode}" == offline ]]; then
  emit_progress 55 database.restore '正在导入并校验离线签名病毒库'
  copy_offline_database
else
  emit_progress 55 database.update.started '正在使用受信任镜像初始化签名病毒库'
  run_initial_database_update
fi
validate_database_files "${data_dir}"
systemctl enable --now "${service_name}.service"
if [[ "${install_mode}" == center && "${update_mode}" == auto ]]; then
  systemctl enable --now "${update_timer_name}"
fi
wait_for_healthy || { health_failure_detail; die 'SERVICE_NOT_READY: ClamAV Unix Socket probe did not become healthy.'; }
commit_installation
security_validate_live_native
security_point_finished
trap - EXIT INT TERM
emit_progress 100 install_completed 'ClamAV 已安装，统一 Unix Socket 服务与病毒库探针均已验证'
