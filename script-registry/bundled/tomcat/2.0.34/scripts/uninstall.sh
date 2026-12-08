#!/usr/bin/env bash
set -Eeuo pipefail
source "$(dirname "$0")/common.sh"
require_root
load_persisted_parameters
ensure_managed_service_ownership
# Stop before disabling or removing any managed files. In particular, a
# RefuseManualStop unit must retain its program, private JDK and application data.
load_state="$(systemctl show "${service_name}.service" --property LoadState)" || die "TOMCAT_STOP_FAILED: cannot inspect the managed service; files preserved"
if [[ "${load_state}" != LoadState=not-found ]]; then
  systemctl stop "${service_name}.service" || die "TOMCAT_STOP_FAILED: managed service did not stop; files preserved"
  active_state="$(systemctl show "${service_name}.service" --property ActiveState)" || die "TOMCAT_STOP_FAILED: cannot confirm inactive state; files preserved"
  main_pid="$(systemctl show "${service_name}.service" --property MainPID)" || die "TOMCAT_STOP_FAILED: cannot confirm daemon exit; files preserved"
  [[ ( "${active_state}" == ActiveState=inactive || "${active_state}" == ActiveState=failed ) && "${main_pid}" == MainPID=0 ]] || die "TOMCAT_STOP_FAILED: managed daemon remains active; files preserved"
  systemctl disable "${service_name}.service" || die "TOMCAT_DISABLE_FAILED: files preserved after stopping the service"
  if [[ "${active_state}" == ActiveState=failed ]]; then
    systemctl reset-failed "${service_name}.service" || die "TOMCAT_RESET_STATE_FAILED: stopped service failure state could not be cleared; files preserved"
  fi
fi
rm -f -- "${service_unit}"
systemctl daemon-reload
rm -rf -- "${install_dir}"
if [[ "${UNINSTALL_CONFIRM_DATA_DELETION:-false}" == true ]]; then
  rm -rf -- "${data_dir}"
else
  printf 'Tomcat data preserved at %s. Set UNINSTALL_CONFIRM_DATA_DELETION=true to delete it.\n' "${data_dir}"
fi
rm -rf -- "${java_home}"
if [[ -f "${java_ldconfig_file}" ]]; then
  rm -f -- "${java_ldconfig_file}"
  ldconfig
fi
remove_all_managed_path_acl
rm -f -- "${install_parameters_file}" "${installed_state_file}"
printf 'Tomcat program and managed JDK removed.\n'
