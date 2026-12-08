#!/usr/bin/env bash
set -Eeuo pipefail
source "$(dirname "$0")/common.sh"

operation="${ONEINSTACK_CONFIG_OPERATION:-get}"
expected_revision="${ONEINSTACK_CONFIG_REVISION:-}"
backup_root="${state_dir}/config-backups"
begin_marker="# BEGIN ONEINSTACK PANEL RUNTIME"
end_marker="# END ONEINSTACK PANEL RUNTIME"

revision() { sha256sum "${config_file}" | awk '{print $1}'; }
configured_value() {
  local wanted="${1//_/-}" fallback="$2" option key value result="$2"
  while IFS= read -r option; do
    [[ "${option}" == --* ]] || continue
    option="${option#--}"; option="${option#loose-}"
    key="${option%%=*}"; key="${key//_/-}"
    if [[ "${key}" == "${wanted}" ]]; then
      if [[ "${option}" == *=* ]]; then value="${option#*=}"; else value=ON; fi
      result="${value}"
    elif [[ "${key}" == "skip-${wanted}" || "${key}" == "disable-${wanted}" ]]; then result=OFF
    fi
  done <<<"${native_options}"
  [[ "${result}" != *[$'\n\r\t']* ]] || die "MYSQL_CONFIG_READ_UNSUPPORTED: A configuration field cannot be represented safely."
  printf '%s' "${result:-${fallback}}"
}
last_number() { configured_value "$1" "$2"; }
last_size_mb() {
  local value amount unit
  value="$(configured_value "$1" "$(( $2 * 1048576 ))")"
  [[ "${value}" =~ ^([0-9]{1,15})([KkMmGg]?)$ ]] || die "MYSQL_CONFIG_READ_UNSUPPORTED: A size field is not supported by this editor."
  amount="$((10#${BASH_REMATCH[1]}))"; unit="${BASH_REMATCH[2]}"
  case "${unit}" in K|k) printf '%s' "$((amount / 1024))" ;; M|m) printf '%s' "${amount}" ;; G|g) printf '%s' "$((amount * 1024))" ;; *) printf '%s' "$((amount / 1048576))" ;; esac
}
last_string() { configured_value "$1" "$2"; }

unit_string() {
  local key="$1" fallback="$2" value
  value="$(sed -nE "s/^[[:space:]]*${key}=[[:space:]]*([^[:space:]#]+).*/\\1/p" "${unit_file}" 2>/dev/null | tail -n1)"
  printf '%s' "${value:-${fallback}}"
}
wait_for_port() {
  local port="$1"
  for _ in $(seq 1 60); do
    if ss -H -ltn "sport = :${port}" 2>/dev/null | grep -Eq "[:.]${port}[[:space:]]"; then
      return 0
    fi
    sleep 1
  done
  die "MySQL did not listen on port ${port} after restart."
}
prune_backups() {
  local -a backups=(); local item outcome
  while IFS= read -r item; do
    [[ -d "${item}" && ! -L "${item}" && -f "${item}/result" && ! -L "${item}/result" ]] || continue
    outcome="$(<"${item}/result")"
    case "${outcome}" in verified|restored|aborted) backups+=("${item}") ;; esac
  done < <(find "${backup_root}" -mindepth 1 -maxdepth 1 -type d -printf '%T@ %p\n' 2>/dev/null | LC_ALL=C sort -rn | cut -d' ' -f2-)
  local index
  for ((index=20; index<${#backups[@]}; index++)); do rm -rf -- "${backups[index]}"; done
}


validate_inputs
[[ -f "${config_file}" && -x "${install_dir}/bin/mysqld" ]] || die "MySQL configuration is unavailable."
if [[ "${operation}" == "get" ]]; then
  [[ -x "${install_dir}/bin/my_print_defaults" ]] || die "MYSQL_CONFIG_READER_UNAVAILABLE: The native option reader is missing."
  native_options="$("${install_dir}/bin/my_print_defaults" --defaults-file="${config_file}" mysqld 2>/dev/null)" || die "MYSQL_CONFIG_READ_FAILED: Cannot read the effective server options."
  slow_query_log="$(configured_value slow_query_log OFF)"
  case "${slow_query_log^^}" in ON|1) slow_query_log=true ;; *) slow_query_log=false ;; esac
  effective_port="$(last_number port "${mysql_port}")"
  effective_bind_address="$(last_string bind-address "${bind_address}")"
  effective_install_dir="$(last_string basedir "${install_dir}")"
  effective_data_dir="$(last_string datadir "${data_dir}")"
  effective_log_file="$(last_string log-error "${log_dir}/mysql-error.log")"
  effective_log_dir="$(dirname -- "${effective_log_file}")"
  effective_run_user="$(last_string user "${run_user}")"
  effective_run_group="${run_group}"
  if [[ -f "${unit_file}" ]]; then
    effective_run_user="$(unit_string User "${effective_run_user}")"
    effective_run_group="$(unit_string Group "${effective_run_group}")"
  fi
  printf 'component=mysql\nrevision=%s\napply_mode=restart\n' "$(revision)"
  printf 'mysqlPort=%s\nbindAddress=%s\ninstallDir=%s\ndataDir=%s\nlogDir=%s\nrunUser=%s\nrunGroup=%s\n' \
    "${effective_port}" "${effective_bind_address}" "${effective_install_dir}" "${effective_data_dir}" \
    "${effective_log_dir}" "${effective_run_user}" "${effective_run_group}"
  printf 'runtime.port=%s\nruntime.bindAddress=%s\nruntime.installDir=%s\nruntime.dataDir=%s\nruntime.logDir=%s\nruntime.runUser=%s\nruntime.runGroup=%s\n' \
    "${effective_port}" "${effective_bind_address}" "${effective_install_dir}" "${effective_data_dir}" "${effective_log_dir}" "${effective_run_user}" "${effective_run_group}"
  printf 'maxConnections=%s\nmaxAllowedPacket=%s\ninnodbBufferPoolSize=%s\nslowQueryLog=%s\nlongQueryTime=%s\n' \
    "$(last_number max_connections 300)" "$(last_size_mb max_allowed_packet 64)" \
    "$(last_size_mb innodb_buffer_pool_size 128)" "${slow_query_log}" "$(last_number long_query_time 10)"
  exit 0
fi

[[ "${operation}" == "apply" ]] || die "Unsupported configuration operation."
require_root
mysql_action_lock
mysql_assert_pending_unchanged
mysql_assert_unit_ownership
mysql_task_identity >/dev/null
[[ ! -d "${rollback_dir}" ]] || die "MYSQL_RECOVERY_PENDING: Complete the pending task before changing configuration."
[[ "${expected_revision}" =~ ^[0-9a-f]{64}$ ]] || die "Invalid configuration revision."
[[ "$(revision)" == "${expected_revision}" ]] || {
  printf 'Configuration changed since preview; refresh and try again.\n' >&2
  exit 75
}
max_connections="${ONEINSTACK_CONFIG_MAX_CONNECTIONS:-}"
max_allowed_packet="${ONEINSTACK_CONFIG_MAX_ALLOWED_PACKET:-}"
buffer_pool="${ONEINSTACK_CONFIG_INNODB_BUFFER_POOL_SIZE:-}"
slow_query_log="${ONEINSTACK_CONFIG_SLOW_QUERY_LOG:-}"
long_query_time="${ONEINSTACK_CONFIG_LONG_QUERY_TIME:-}"
target_mysql_port="${ONEINSTACK_CONFIG_MYSQL_PORT:-${mysql_port}}"
target_bind_address="${ONEINSTACK_CONFIG_BIND_ADDRESS:-${bind_address}}"
target_install_dir="${ONEINSTACK_CONFIG_INSTALL_DIR:-${install_dir}}"
target_data_dir="${ONEINSTACK_CONFIG_DATA_DIR:-${data_dir}}"
target_log_dir="${ONEINSTACK_CONFIG_LOG_DIR:-${log_dir}}"
target_run_user="${ONEINSTACK_CONFIG_RUN_USER:-${run_user}}"
target_run_group="${ONEINSTACK_CONFIG_RUN_GROUP:-${run_group}}"
[[ "${max_connections}" =~ ^[0-9]+$ && "${max_connections}" -ge 10 && "${max_connections}" -le 100000 ]] || die "Invalid maxConnections."
[[ "${max_allowed_packet}" =~ ^[0-9]+$ && "${max_allowed_packet}" -ge 1 && "${max_allowed_packet}" -le 1024 ]] || die "Invalid maxAllowedPacket."
[[ "${buffer_pool}" =~ ^[0-9]+$ && "${buffer_pool}" -ge 128 && "${buffer_pool}" -le 1048576 ]] || die "Invalid innodbBufferPoolSize."
[[ "${slow_query_log}" == "true" || "${slow_query_log}" == "false" ]] || die "Invalid slowQueryLog."
[[ "${long_query_time}" =~ ^[0-9]+$ && "${long_query_time}" -ge 1 && "${long_query_time}" -le 600 ]] || die "Invalid longQueryTime."
[[ "${target_mysql_port}" =~ ^[0-9]+$ && "${target_mysql_port}" -ge 1 && "${target_mysql_port}" -le 65535 ]] || die "Invalid mysqlPort."
[[ "${target_bind_address}" =~ ^[0-9a-fA-F:.]+$ ]] || die "bindAddress must be an IP address."
validate_path "${target_install_dir}" INSTALL_DIR
validate_path "${target_data_dir}" DATA_DIR
validate_path "${target_log_dir}" LOG_DIR
[[ "${target_install_dir}" == "${install_dir}" ]] || die "INSTALL_DIR cannot be changed after MySQL installation; reinstall with the new directory."
[[ "${target_data_dir}" == "${data_dir}" ]] || die "DATA_DIR cannot be changed by the configuration action; use a data migration flow."
[[ "${target_run_user}" == "${run_user}" ]] || die "RUN_USER cannot be changed by the configuration action; reinstall with the new runtime account."
[[ "${target_run_group}" == "${run_group}" ]] || die "RUN_GROUP cannot be changed by the configuration action; reinstall with the new runtime group."
case "${target_install_dir}${target_data_dir}${target_log_dir}" in
  *[[:space:]]*) die "MySQL configuration paths cannot contain spaces." ;;
esac

original_port="${mysql_port}"
original_bind="${bind_address}"
original_log="${log_dir}"
original_active=false
service_is_active && original_active=true
original_boot="$(mysql_systemd_property mysql.service UnitFileState)"
mysql_guard_control_path "${backup_root}"
[[ -d "${backup_root}" ]] || install -d -m 0750 -- "${backup_root}"
backup_dir="$(mktemp -d "${backup_root}/config-${ONEINSTACK_TASK_ID}.XXXXXX")"
mysql_task_identity >"${backup_dir}/identity"
cp -a -- "${config_file}" "${backup_dir}/my.cnf"
original_config="$(mysql_file_fingerprint "${backup_dir}/my.cnf")"
original_parameters=absent
if [[ -e "${install_parameters_file}" ]]; then
  mysql_guard_control_path "${install_parameters_file}"
  cp -a -- "${install_parameters_file}" "${backup_dir}/install-parameters"
  original_parameters="$(mysql_file_fingerprint "${backup_dir}/install-parameters")"
fi
candidate=""; parameters_candidate=""
candidate_fingerprint=""; parameters_fingerprint=""
publish_intended=false; success=false; log_created=false; log_identity=""

finish_configuration() {
  local status="$?" current_config current_parameters current_boot restore result=aborted recovery_ok=true
  trap - EXIT ERR INT TERM
  set +e
  if [[ "${success}" != true ]]; then
    current_config="$(mysql_file_fingerprint "${config_file}")" || recovery_ok=false
    if [[ -e "${install_parameters_file}" ]]; then
      current_parameters="$(mysql_file_fingerprint "${install_parameters_file}")" || recovery_ok=false
    else current_parameters=absent; fi
    current_boot="$(mysql_systemd_property mysql.service UnitFileState)" || recovery_ok=false
    # Inspect both controls before restoring either one. Unknown edits are retained.
    if [[ "${publish_intended}" == true && "${current_config}" != "${candidate_fingerprint}" && "${current_config}" != "${original_config}" ]]; then recovery_ok=false; fi
    if [[ "${current_parameters}" != "${original_parameters}" &&
          ( -z "${parameters_fingerprint}" || "${current_parameters}" != "${parameters_fingerprint}" ) ]]; then recovery_ok=false; fi
    [[ "${current_boot}" == "${original_boot}" ]] || recovery_ok=false
    if [[ "${original_active}" != true ]] && service_is_active; then recovery_ok=false; fi
    if [[ "${recovery_ok}" == true && "${publish_intended}" == true && "${current_config}" == "${candidate_fingerprint}" ]]; then
      if (service_stop) >>"${backup_dir}/recovery.log" 2>&1; then
        restore="$(mktemp "$(dirname -- "${config_file}")/.oneinstack-mycnf-restore.XXXXXX")"
        if cp --preserve=all -- "${backup_dir}/my.cnf" "${restore}" && mv -f -- "${restore}" "${config_file}"; then result=restored
        else recovery_ok=false; fi
      else recovery_ok=false; fi
    fi
    if [[ "${recovery_ok}" == true && "${current_parameters}" != "${original_parameters}" ]]; then
      if [[ "${original_parameters}" == absent ]]; then rm -f -- "${install_parameters_file}"
      else
        restore="$(mktemp "${state_dir}/.mysql-parameters-restore.XXXXXX")"
        cp --preserve=all -- "${backup_dir}/install-parameters" "${restore}" && mv -f -- "${restore}" "${install_parameters_file}" || recovery_ok=false
      fi
    fi
    mysql_port="${original_port}"; bind_address="${original_bind}"; log_dir="${original_log}"
    if [[ "${recovery_ok}" == true && "${publish_intended}" == true ]]; then
      [[ "$(mysql_file_fingerprint "${config_file}")" == "${original_config}" ]] || recovery_ok=false
    fi
    if [[ "${recovery_ok}" == true ]]; then
      if [[ -e "${install_parameters_file}" ]]; then
        [[ "$(mysql_file_fingerprint "${install_parameters_file}")" == "${original_parameters}" ]] || recovery_ok=false
      else [[ "${original_parameters}" == absent ]] || recovery_ok=false; fi
    fi
    if [[ "${recovery_ok}" == true && "${original_active}" == true ]] && ! service_is_active; then
      (service_start) >>"${backup_dir}/recovery.log" 2>&1 || recovery_ok=false
    fi
    if [[ "${recovery_ok}" != true ]]; then
      result=recovery_pending
      printf 'ERROR: MYSQL_CONFIG_RECOVERY_PENDING: Preserve the configuration recovery point and review the interrupted operation.\n' >&2
    fi
    [[ "${status}" != 0 ]] || status=1
  else result=verified; fi
  rm -f -- "${candidate:-}" "${parameters_candidate:-}"
  if [[ "${success}" != true && "${log_created}" == true && -d "${target_log_dir}" &&
        "$(stat -c '%d:%i' -- "${target_log_dir}")" == "${log_identity}" ]]; then
    rmdir -- "${target_log_dir}" 2>/dev/null || true
  fi
  printf '%s\n' "${result}" >"${backup_dir}/result"
  exit "${status}"
}

trap finish_configuration EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

# Existing log directories retain their owner, mode and third-party ACLs.
mysql_guard_control_path "$(dirname -- "${target_log_dir}")"
if [[ ! -e "${target_log_dir}" ]]; then
  runtime_access_as "${run_user}" -x "$(dirname -- "${target_log_dir}")" || die "MYSQL_LOG_PARENT_INACCESSIBLE: The runtime user cannot traverse the new log parent."
  install -d -o "${run_user}" -g "${run_group}" -m 0750 -- "${target_log_dir}"
  log_created=true
  log_identity="$(stat -c '%d:%i' -- "${target_log_dir}")"
fi
[[ -d "${target_log_dir}" && ! -L "${target_log_dir}" ]] || die "MYSQL_LOG_PATH_UNSAFE: The selected log directory is unavailable."
runtime_access_as "${run_user}" -w "${target_log_dir}" && runtime_access_as "${run_user}" -x "${target_log_dir}" || die "MYSQL_LOG_PATH_INACCESSIBLE: The runtime user cannot write the selected log directory."

emit_progress 8 config_snapshot "正在创建 MySQL 配置快照"
candidate="$(mktemp "$(dirname -- "${config_file}")/.oneinstack-mycnf.XXXXXX")"
cp --preserve=all -- "${config_file}" "${candidate}"
sed "/^${begin_marker}$/,/^${end_marker}$/d" "${config_file}" >"${backup_dir}/rewrite"
cat "${backup_dir}/rewrite" >"${candidate}"
cat >>"${candidate}" <<EOF

${begin_marker}
[mysqld]
port=${target_mysql_port}
bind-address=${target_bind_address}
basedir=${target_install_dir}
datadir=${target_data_dir}
log-error=${target_log_dir}/mysql-error.log
user=${target_run_user}
max_connections=${max_connections}
max_allowed_packet=${max_allowed_packet}M
innodb_buffer_pool_size=${buffer_pool}M
slow_query_log=$([[ "${slow_query_log}" == "true" ]] && printf ON || printf OFF)
long_query_time=${long_query_time}
${end_marker}
EOF
mysql_port="${target_mysql_port}"; bind_address="${target_bind_address}"; log_dir="${target_log_dir}"
parameters_candidate="$(mktemp "${backup_dir}/parameters.XXXXXX")"
write_install_parameters "${parameters_candidate}"
parameters_fingerprint="$(mysql_file_fingerprint "${parameters_candidate}")"
mysql_port="${original_port}"; bind_address="${original_bind}"; log_dir="${original_log}"
candidate_fingerprint="$(mysql_file_fingerprint "${candidate}")"

emit_progress 35 config_validate "正在校验 MySQL 候选配置"
"${install_dir}/bin/mysqld" --defaults-file="${candidate}" --validate-config --user="${run_user}" >"${backup_dir}/validation.log" 2>&1 || die "MYSQL_CONFIG_INVALID: The candidate configuration failed native validation."
[[ "$(mysql_file_fingerprint "${config_file}")" == "${original_config}" ]] || die "MYSQL_CONFIG_CHANGED: Refresh the configuration preview before retrying."
mysql_assert_unit_ownership
if [[ "${original_active}" == true ]]; then
  service_is_active || die "MYSQL_CONFIG_SERVICE_CHANGED: The service state changed since preview."
else
  ! service_is_active || die "MYSQL_CONFIG_SERVICE_CHANGED: The service state changed since preview."
fi
if [[ "${original_active}" == true ]]; then
  emit_progress 50 config_stop "正在停止 MySQL 以发布已校验配置"
  service_stop
fi
publish_intended=true
emit_progress 62 config_publish "正在原子发布 MySQL 配置"
mv -f -- "${candidate}" "${config_file}"
mysql_port="${target_mysql_port}"; bind_address="${target_bind_address}"; log_dir="${target_log_dir}"
if [[ "${original_active}" == true ]]; then
  emit_progress 80 config_restart "正在启动 MySQL"
  service_start
  service_is_active || die "MYSQL_CONFIG_SERVICE_UNHEALTHY: The managed service is not active."
  wait_for_port "${target_mysql_port}"
fi
[[ "$(mysql_systemd_property mysql.service UnitFileState)" == "${original_boot}" ]] || die "MYSQL_CONFIG_BOOT_POLICY_CHANGED: The service boot policy changed externally."
[[ "$(mysql_file_fingerprint "${config_file}")" == "${candidate_fingerprint}" ]] || die "MYSQL_CONFIG_CHANGED: The published configuration changed externally."
if [[ -e "${install_parameters_file}" ]]; then
  [[ "$(mysql_file_fingerprint "${install_parameters_file}")" == "${original_parameters}" ]] || die "MYSQL_PARAMETER_STATE_CHANGED: The parameter state changed externally."
else [[ "${original_parameters}" == absent ]] || die "MYSQL_PARAMETER_STATE_CHANGED: The parameter state changed externally."; fi
mv -f -- "${parameters_candidate}" "${install_parameters_file}"
success=true
prune_backups
emit_progress 100 config_applied "MySQL 配置已生效"
printf 'Configuration backup: %s\n' "$(basename -- "${backup_dir}")"
