#!/usr/bin/env bash
# Scoped to this Nginx package. No system policy, vendor package or foreign
# service is replaced to make an otherwise unsupported installation succeed.
# shellcheck disable=SC2034,SC2154
nginx_security_entry="$(basename -- "${BASH_SOURCE[2]:-unknown}")"
nginx_security_locked=false

nginx_security_task() {
  [[ "${ONEINSTACK_TASK_ID:-}" =~ ^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$ ]] ||
    die 'NGINX_TASK_ID_REQUIRED: a canonical task ID is required for installation and recovery.'
}
nginx_security_protected_ancestors() {
  local path="$1" owner mode
  while [[ ! -e "${path}" ]]; do path="$(dirname -- "${path}")"; done
  while :; do
    owner="$(stat -c '%u' -- "${path}")"; mode="$(stat -c '%a' -- "${path}")"
    [[ "${owner}" == 0 ]] || die 'NGINX_CONTROL_OWNER_UNSAFE: runtime/state control paths require root ownership.'
    if (( (8#${mode} & 0022) != 0 )); then
      [[ -d "${path}" ]] && (( (8#${mode} & 01000) != 0 )) ||
        die 'NGINX_CONTROL_WRITABLE: runtime/state control paths cannot be writable by another account.'
    fi
    [[ "${path}" != / ]] || break
    path="$(dirname -- "${path}")"
  done
}
nginx_security_paths() {
  local path left right
  for path in "${state_root}" "${install_dir}" "${web_root}" "${log_dir}" "${php_fpm_socket}"; do
    validate_path "${path}" Nginx_path
    [[ "${path}" =~ ^/[A-Za-z0-9_./-]+$ ]] || die 'NGINX_PATH_UNSUPPORTED: service/configuration paths require plain normalized absolute names.'
  done
  for path in "${state_root}" "${install_dir}" "${web_root}" "${log_dir}"; do
    case "${path}" in
      /bin|/bin/*|/sbin|/sbin/*|/lib|/lib/*|/lib64|/lib64/*|/proc|/proc/*|/sys|/sys/*|/dev|/dev/*|/boot|/boot/*|/etc|/etc/*|/var/lib|/var/log|/var/cache|/run|/usr/bin|/usr/bin/*|/usr/sbin|/usr/sbin/*|/usr/lib|/usr/lib/*|/usr/lib64|/usr/lib64/*)
        die 'NGINX_PATH_UNSAFE: component roots cannot replace system control directories.';;
    esac
  done
  for left in "${state_root}" "${install_dir}" "${web_root}" "${log_dir}"; do
    for right in "${state_root}" "${install_dir}" "${web_root}" "${log_dir}"; do
      [[ "${left}" == "${right}" ]] && continue
      [[ "${left}" != "${right}"/* ]] || die 'NGINX_PATH_OVERLAP: runtime, website, logs and state roots must not overlap.'
    done
  done
  [[ "${state_root}" != "${install_dir}" && "${state_root}" != "${web_root}" && "${state_root}" != "${log_dir}" && "${install_dir}" != "${web_root}" && "${install_dir}" != "${log_dir}" && "${web_root}" != "${log_dir}" ]] || die 'NGINX_PATH_OVERLAP: component roots must be distinct.'
  for path in "${state_dir}" "${rollback_dir}" "${state_dir}/removed" "${install_dir}"; do
    [[ ! -L "${path}" ]] || die 'NGINX_PATH_UNSAFE: state/runtime roots must not be symbolic links.'
  done
  nginx_security_protected_ancestors "${state_dir}"
}
nginx_security_owner() {
  nginx_security_task
  [[ ! -L "${rollback_dir}" && -f "${rollback_dir}/task-id" && "$(cat -- "${rollback_dir}/task-id")" == "${ONEINSTACK_TASK_ID}" ]] ||
    die 'NGINX_RECOVERY_OWNERSHIP_MISMATCH: recovery belongs to another task; preserve its files and original owner.'
}
nginx_security_tar() {
  tar --acls --xattrs --xattrs-include='user.*' --selinux --format=pax \
    --pax-option='exthdr.name=%d/PaxHeaders/%f,delete=atime,delete=ctime' "$@"
}
nginx_security_tar_required() {
  local help
  help="$(tar --help)"
  [[ "${help}" == *--acls* && "${help}" == *--xattrs* && "${help}" == *--selinux* ]] ||
    die 'NGINX_BACKUP_FORMAT_UNAVAILABLE: native GNU tar must preserve ACLs, user xattrs and SELinux metadata.'
}
nginx_security_cutover_filesystems() {
  local candidate="$1" parent
  parent="$(dirname -- "${install_dir}")"
  while [[ ! -d "${parent}" ]]; do parent="$(dirname -- "${parent}")"; done
  [[ "$(stat -c '%d' "${candidate}")" == "$(stat -c '%d' "${parent}")" && "$(stat -c '%d' "${state_dir}")" == "$(stat -c '%d' "${parent}")" ]] ||
    die 'NGINX_ATOMIC_CUTOVER_UNAVAILABLE: staging, runtime and recovery must support an atomic rename on the same filesystem; original service preserved.'
}
nginx_security_atomic_move() {
  [[ ! -e "$2" && ! -L "$2" ]] || die 'NGINX_CUTOVER_DESTINATION_CHANGED: preserve the existing destination and recovery point.'
  perl -e 'rename($ARGV[0], $ARGV[1]) or die "atomic Nginx rename failed: $!\n"' -- "$1" "$2"
}
nginx_security_control_roots() {
  printf '%s\n' "${install_dir}/conf" "${install_dir}/certs" "${install_dir}/sbin/nginx" \
    "${unit_file}" "${unit_file}.d" "${install_parameters_file}" "${state_dir}/version" \
    "${state_dir}/pending-version" "${state_dir}/removed-current" "${managed_path_acl_file}" "${managed_php_socket_members_file}"
}
nginx_security_paths_present() {
  local path
  while IFS= read -r path; do
    if [[ -e "${path}" || -L "${path}" ]]; then printf '%s\0' "${path#/}"; fi
  done < <(nginx_security_control_roots)
}
nginx_security_fingerprint() {
  {
    nginx_security_paths_present | nginx_security_tar -C / --null -T - -cpf -
    if systemd_available; then
      systemctl is-enabled "${service_name}.service" 2>/dev/null || true
    fi
  } | sha256sum | awk '{print $1}'
}
nginx_security_after() {
  nginx_security_owner
  nginx_security_fingerprint >"${rollback_dir}/control-after-sha256"
}
nginx_security_assert_point() {
  nginx_security_owner
  if [[ -f "${rollback_dir}/control-after-sha256" ]]; then
    [[ "$(nginx_security_fingerprint)" == "$(cat -- "${rollback_dir}/control-after-sha256")" ]] ||
      die 'NGINX_CONTROL_CHANGED: runtime/config/unit or boot policy changed outside the original task; recovery point retained.'
  elif [[ -f "${rollback_dir}/files-prepared" ]]; then
    die 'NGINX_RECOVERY_INCOMPLETE: cutover was interrupted before its identity was recorded; inspect the original point before recovery.'
  fi
}
nginx_security_lock() {
  [[ "${nginx_security_locked}" != true ]] || return 0
  nginx_security_paths
  require_command flock
  local readonly=false
  if [[ "${nginx_security_entry}" == status.sh || ( "${nginx_security_entry}" == config.sh && "${ONEINSTACK_CONFIG_OPERATION:-get}" == get ) ]]; then readonly=true; fi
  if [[ "${readonly}" == true ]]; then
    if [[ -f "${state_dir}/action.lock" && ! -L "${state_dir}/action.lock" ]]; then
      exec 9<"${state_dir}/action.lock"
      flock -s -w 3 9 || die 'NGINX_ACTION_BUSY: status cannot read an in-flight action.'
    fi
    return 0
  fi
  require_root
  [[ -d "${state_dir}" ]] || install -d -m 0750 -- "${state_dir}"
  [[ ! -L "${state_dir}/action.lock" ]] || die 'NGINX_STATE_UNSAFE: action lock cannot be a symbolic link.'
  exec 9>"${state_dir}/action.lock"
  flock -w 30 9 || die 'NGINX_ACTION_BUSY: another Nginx action is running.'
  nginx_security_locked=true
  if [[ -d "${rollback_dir}" && ! -f "${rollback_dir}/restored" ]]; then
    nginx_security_assert_point
    case "${nginx_security_entry}" in
      configure.sh|verify.sh|rollback.sh|precheck.sh|start.sh|stop.sh|restart.sh|reload.sh) ;;
      install.sh)
        [[ -f "${rollback_dir}/install-finished" ]] || die 'NGINX_RECOVERY_PENDING: recover the original unfinished cutover before retrying installation.'
        printf 'Nginx files already staged by the original task; continue configure and verify.\n'
        exit 0;;
      *) die 'NGINX_RECOVERY_PENDING: complete or recover the original install task before another mutation.';;
    esac
  elif [[ -f "${state_dir}/pending-version" ]]; then
    die 'NGINX_RECOVERY_ORPHANED: pending installation has no usable recovery point; preserve it for explicit repair.'
  fi
}
nginx_security_no_mounts() {
  local root="$1" encoded
  encoded="${root//\\/\\134}"; encoded="${encoded// /\\040}"
  awk -v root="${encoded}" '$5 == root || index($5,root "/") == 1 {found=1} END {exit !found}' /proc/self/mountinfo &&
    die 'NGINX_MOUNTED_CONTROL_ROOT: preserve mounted runtime/configuration paths; an explicit migration is required.'
  return 0
}
nginx_security_preflight() {
  nginx_security_task
  nginx_security_tar_required
  nginx_security_no_mounts "${install_dir}"
  nginx_security_no_mounts "${state_dir}"
  nginx_security_no_mounts "${unit_file}"
  nginx_security_no_mounts "${unit_file}.d"
  [[ -r "/proc/$$/task/$$/children" ]] || die 'NGINX_PROCESS_PROBE_UNAVAILABLE: native process child/status identity is required before cutover.'
  if [[ "$(cat /proc/1/comm)" == systemd ]] && ! systemd_available; then
    die 'NGINX_SYSTEMD_UNAVAILABLE: restore native systemd access before installation; do not fall back to a direct daemon.'
  fi
  if id "${run_user}" >/dev/null 2>&1; then
    [[ "$(id -u "${run_user}")" != 0 ]] || die 'NGINX_WORKER_PRIVILEGE_INVALID: Nginx workers must use a non-root account.'
  fi
  if [[ -e "${install_dir}" ]]; then
    [[ -d "${install_dir}" && -d "${install_dir}/sbin" && ! -L "${install_dir}/sbin" &&
       -d "${install_dir}/conf" && ! -L "${install_dir}/conf" &&
       -f "${nginx_binary}" && ! -L "${nginx_binary}" && -f "${install_dir}/conf/nginx.conf" ]] ||
      die 'NGINX_UNOWNED_PREFIX: preserve the existing directory; it is not a recognized Nginx runtime.'
    nginx_security_protected_ancestors "${nginx_binary}"
    nginx_security_protected_ancestors "${install_dir}/conf/nginx.conf"
    if [[ ! -f "${state_dir}/version" && "${ONEINSTACK_NGINX_MIGRATION:-false}" != true ]]; then
      die 'NGINX_MIGRATION_REQUIRED: explicitly qualify migration of the existing unmanaged Nginx installation.'
    fi
  fi
  if [[ -e "${unit_file}" || -L "${unit_file}" || -e "${unit_file}.d" ]]; then
    [[ -f "${state_dir}/version" && -f "${unit_file}" && ! -L "${unit_file}" ]] ||
      die 'NGINX_UNMANAGED_UNIT_CONFLICT: preserve the existing unit/drop-ins and recover their original owner.'
    local start
    start="$(systemctl_property_value "${service_name}.service" ExecStart)"
    [[ "${start}" == *"path=${nginx_binary} ;"* || "${start}" == *"path=${nginx_binary};"* ]] ||
      die 'NGINX_UNIT_IDENTITY_MISMATCH: managed unit does not execute this Nginx prefix.'
    nginx_security_protected_ancestors "${unit_file}"
  fi
  if external_nginx_detected; then
    die 'NGINX_NATIVE_PACKAGE_MIGRATION_UNQUALIFIED: preserve the distribution package and /etc/nginx; qualify its migration separately.'
  fi
  nginx_security_select_removed
  return 0
}
# Preserve-uninstall records bind complete owned controls to their original
# paths. Legacy untyped removal directories require an explicit migration;
# copying only conf.d would silently lose TLS material and custom main config.
nginx_security_removal_paths() {
  printf '%s\n' "${state_dir}" "${install_dir}" "${web_root}" "${log_dir}" "${run_user}" "${run_group}" "${unit_file}"
}
nginx_security_removed_digest() {
  local snapshot="$1"
  find "${snapshot}" -mindepth 1 -maxdepth 1 ! -name removed-integrity-sha256 -printf '%f\0' |
    LC_ALL=C sort -z | nginx_security_tar -C "${snapshot}" --null -T - -cpf - | sha256sum | awk '{print $1}'
}
nginx_security_removed_record() {
  local reference="$1" snapshot
  [[ "${reference}" =~ ^preserved-[A-Za-z0-9]+$ ]] || die 'NGINX_REMOVED_RECORD_INVALID: preserve the original removal record for inspection.'
  snapshot="${state_dir}/removed/${reference}/snapshot"
  [[ -d "${snapshot}" && ! -L "${state_dir}/removed" && ! -L "${state_dir}/removed/${reference}" && ! -L "${snapshot}" ]] ||
    die 'NGINX_REMOVED_RECORD_INVALID: the owned removal snapshot is unavailable.'
  nginx_security_protected_ancestors "${snapshot}"
  nginx_security_no_mounts "${snapshot}"
  [[ -f "${snapshot}/removal-kind" && ! -L "${snapshot}/removal-kind" && "$(cat "${snapshot}/removal-kind")" == preserve-uninstall-v1 &&
     -f "${snapshot}/removed-integrity-sha256" && ! -L "${snapshot}/removed-integrity-sha256" &&
     -d "${snapshot}/install/sbin" && ! -L "${snapshot}/install/sbin" &&
     -d "${snapshot}/install/conf" && ! -L "${snapshot}/install/conf" &&
     -f "${snapshot}/install/conf/nginx.conf" && -f "${snapshot}/nginx.service" ]] ||
    die 'NGINX_REMOVED_LAYOUT_UNQUALIFIED: restore the complete original layout through an explicit migration.'
  cmp -s "${snapshot}/removal-paths" <(nginx_security_removal_paths) ||
    die 'NGINX_REMOVED_PATH_MISMATCH: retained configuration belongs to different paths or runtime accounts; original data preserved.'
  [[ "$(nginx_security_removed_digest "${snapshot}")" == "$(cat "${snapshot}/removed-integrity-sha256")" ]] ||
    die 'NGINX_REMOVED_CONTROL_CHANGED: retained runtime/configuration/unit metadata changed; preserve the original snapshot.'
  nginx_removed_source="${snapshot}"
  nginx_removed_reference="${reference}"
}
nginx_security_select_removed() {
  nginx_removed_source=''; nginx_removed_reference=''
  [[ ! -f "${state_dir}/version" && ! -e "${install_dir}" ]] || return 0
  if [[ -e "${state_dir}/removed-current" || -L "${state_dir}/removed-current" ]]; then
    [[ -f "${state_dir}/removed-current" && ! -L "${state_dir}/removed-current" ]] ||
      die 'NGINX_REMOVED_RECORD_INVALID: removal ownership must be a regular control file.'
    nginx_security_removed_record "$(cat "${state_dir}/removed-current")"
    return 0
  fi
  local candidate
  for candidate in "${state_dir}"/removed/*; do
    [[ ! -d "${candidate}/install/conf" ]] ||
      die 'NGINX_REMOVED_LAYOUT_UNQUALIFIED: legacy retained configuration requires explicit migration before reinstall.'
  done
}
nginx_security_reinstall_record() {
  [[ -f "${rollback_dir}/removed-source" ]] || return 1
  local reference
  reference="$(cat "${rollback_dir}/removed-source")"
  [[ -f "${state_dir}/removed-current" && ! -L "${state_dir}/removed-current" && "$(cat "${state_dir}/removed-current")" == "${reference}" ]] ||
    die 'NGINX_REMOVED_RECORD_CHANGED: preserve the pending reinstall and its original removal record.'
  nginx_security_removed_record "${reference}"
}
nginx_security_restore_removed_unit() {
  nginx_security_reinstall_record || return 0
  [[ ! -f "${rollback_dir}/reinstall-unit-restored" ]] || return 0
  [[ ! -e "${unit_file}" && ! -L "${unit_file}" && ! -e "${unit_file}.d" && ! -L "${unit_file}.d" ]] ||
    die 'NGINX_UNMANAGED_UNIT_CONFLICT: preserve the unit/drop-ins created after removal.'
  cp -a -- "${nginx_removed_source}/nginx.service" "${unit_file}"
  if [[ -e "${nginx_removed_source}/nginx.service.d" || -L "${nginx_removed_source}/nginx.service.d" ]]; then
    cp -a -- "${nginx_removed_source}/nginx.service.d" "${unit_file}.d"
  fi
  : >"${rollback_dir}/reinstall-unit-restored"
}
nginx_security_preserved_configuration() {
  [[ -f "${rollback_dir}/managed-before" || -f "${rollback_dir}/removed-source" ]]
}
nginx_security_finish_reinstall() {
  nginx_security_reinstall_record || return 0
  rm -- "${state_dir}/removed-current"
}
nginx_security_begin_point() {
  nginx_security_preflight
  if [[ -d "${rollback_dir}" ]]; then
    [[ -f "${rollback_dir}/restored" && ! -e "${rollback_dir}/install" && ! -L "${rollback_dir}/install" ]] ||
      die 'NGINX_RECOVERY_PENDING: preserve the original unfinished snapshot.'
    rm -rf -- "${rollback_dir}"
  fi
  mkdir -m 0700 -- "${rollback_dir}"
  printf '%s\n' "${ONEINSTACK_TASK_ID}" >"${rollback_dir}/task-id"
  nginx_security_fingerprint >"${rollback_dir}/control-original-sha256"
  nginx_security_paths_present | nginx_security_tar -C / --null -T - -cpf "${rollback_dir}/control-before.tar"
  sha256sum "${rollback_dir}/control-before.tar" | awk '{print $1}' >"${rollback_dir}/control-before-sha256"
  [[ "$(nginx_security_fingerprint)" == "$(cat "${rollback_dir}/control-original-sha256")" ]] ||
    die 'NGINX_CONTROL_CHANGED: original controls changed during snapshot; no runtime cutover was authorized.'
  [[ ! -f "${state_dir}/version" ]] || : >"${rollback_dir}/managed-before"
}
nginx_security_restore_controls() {
  local path
  [[ -f "${rollback_dir}/control-before.tar" ]] || return 0
  [[ "$(sha256sum "${rollback_dir}/control-before.tar" | awk '{print $1}')" == "$(cat "${rollback_dir}/control-before-sha256")" ]] ||
    die 'NGINX_RECOVERY_SNAPSHOT_CHANGED: original control archive is damaged; preserve recovery data.'
  nginx_security_no_mounts "${install_dir}"
  while IFS= read -r path; do
    [[ ! -e "${path}" && ! -L "${path}" ]] || rm -rf -- "${path}"
  done < <(nginx_security_control_roots)
  nginx_security_tar -C / -xpf "${rollback_dir}/control-before.tar"
}
nginx_security_restore_boot_policy() {
  systemd_available || return 0
  if [[ "$(systemctl_property_value "${service_name}.service" LoadState)" != not-found ]]; then
    if [[ -f "${rollback_dir}/managed-was-enabled" ]]; then systemctl enable "${service_name}.service"; else systemctl disable "${service_name}.service"; fi
  fi
}
nginx_security_master() {
  local pid=''
  if systemd_available && systemctl is-active --quiet "${service_name}.service"; then
    pid="$(systemctl_property_value "${service_name}.service" MainPID)"
  elif [[ -r "${nginx_pid_file}" ]]; then read -r pid <"${nginx_pid_file}"; fi
  [[ "${pid}" =~ ^[0-9]+$ && "${pid}" -gt 1 && -e "/proc/${pid}/exe" && "/proc/${pid}/exe" -ef "${nginx_binary}" ]] || return 1
  printf '%s' "${pid}"
}
nginx_security_live() {
  local pid child uid
  pid="$(nginx_security_master)" || die 'NGINX_LIVE_BINARY_MISMATCH: the active master is not the installed Nginx executable.'
  if awk '$2 ~ /x/ && $6 ~ /^\// && $7 == "(deleted)" {bad=1} END {exit !bad}' "/proc/${pid}/maps"; then
    die 'NGINX_DELETED_RUNTIME_MAPPING: restart the managed service with its current native libraries before verification.'
  fi
  uid="$(id -u "${run_user}")"
  [[ "${uid}" != 0 ]] || die 'NGINX_WORKER_PRIVILEGE_INVALID: worker account is root.'
  local attempt count actual bad
  for attempt in {1..20}; do
    count=0; bad=false
    for child in $(cat "/proc/${pid}/task/${pid}/children"); do
      [[ -r "/proc/${child}/status" ]] || continue
      actual="$(awk '$1=="Uid:" {print $2, $3, $4, $5}' "/proc/${child}/status" 2>/dev/null || true)"
      [[ "${actual}" == "${uid} ${uid} ${uid} ${uid}" ]] || bad=true
      ((++count))
    done
    # A legitimate single-process service must itself be the non-root user.
    if ((count == 0)); then
      actual="$(awk '$1=="Uid:" {print $2, $3, $4, $5}' "/proc/${pid}/status" 2>/dev/null || true)"
      if [[ "${actual}" == "${uid} ${uid} ${uid} ${uid}" ]]; then return 0; fi
    elif [[ "${bad}" == false ]]; then
      return 0
    fi
    sleep 0.25
  done
  die 'NGINX_WORKER_IDENTITY_UNVERIFIED: no settled non-root worker identity could be attested.'
}
nginx_security_listener_owner() {
  local listener="$1" master pid parent found=false
  master="$(nginx_security_master)" || die 'NGINX_FOREIGN_LISTENER: listener is not owned by the selected runtime; original service preserved.'
  while IFS= read -r pid; do
    [[ -n "${pid}" ]] || continue
    found=true
    [[ -e "/proc/${pid}/exe" && "/proc/${pid}/exe" -ef "${nginx_binary}" ]] ||
      die 'NGINX_FOREIGN_LISTENER: another executable also owns the requested port.'
    parent="$(awk '$1=="PPid:" {print $2}' "/proc/${pid}/status")"
    [[ "${pid}" == "${master}" || "${parent}" == "${master}" ]] ||
      die 'NGINX_FOREIGN_LISTENER: a different Nginx master also owns the requested port.'
  done < <(grep -oE 'pid=[0-9]+' <<<"${listener}" | cut -d= -f2 | sort -u)
  [[ "${found}" == true ]] || die 'NGINX_LISTENER_IDENTITY_UNAVAILABLE: process ownership of the listener cannot be verified.'
}
nginx_security_source_identity() {
  local details version
  details="$("${nginx_binary}" -V 2>&1)" || die 'NGINX_RUNTIME_UNAVAILABLE: native build identity cannot be read.'
  version="$(sed -nE 's/^nginx version: nginx\/([0-9]+\.[0-9]+\.[0-9]+)( .*)?$/\1/p' <<<"${details}")"
  [[ "${version}" == "${software_version}" && "${details}" == *"oneinstack-nginx-${package_version}-upstream-${software_version}"* ]] ||
    die 'NGINX_SECURITY_BUILD_REQUIRED: runtime does not match this qualified fixed-source build.'
}
nginx_security_preserve_unit() {
  [[ ( -f "${rollback_dir}/managed-before" && -f "${rollback_dir}/nginx.service" ) || -f "${rollback_dir}/reinstall-unit-restored" ]]
}
nginx_security_configure_service() {
  if nginx_security_reinstall_record; then
    systemctl daemon-reload
    if [[ -f "${nginx_removed_source}/managed-was-enabled" ]]; then systemctl enable "${service_name}.service"; else systemctl disable "${service_name}.service"; fi
    if [[ -f "${nginx_removed_source}/managed-was-active" || -f "${nginx_removed_source}/direct-was-active" ]]; then systemctl start "${service_name}.service"; fi
    return 0
  fi
  if nginx_security_preserve_unit; then
    systemctl daemon-reload
    nginx_security_restore_boot_policy
    if [[ -f "${rollback_dir}/managed-was-active" ]]; then systemctl start "${service_name}.service"; fi
    return 0
  fi
  if legacy_nginx_service_matches; then
    systemctl stop "${legacy_service_name}.service"
    systemctl disable "${legacy_service_name}.service"
  fi
  if [[ -f "${rollback_dir}/legacy-was-active" ]]; then
    if [[ -f "${rollback_dir}/legacy-was-enabled" ]]; then systemctl enable "${service_name}.service"; else systemctl disable "${service_name}.service"; fi
    systemctl start "${service_name}.service"
  else
    systemctl enable --now "${service_name}.service"
  fi
}
nginx_security_originally_stopped() {
  if nginx_security_reinstall_record; then
    [[ ! -f "${nginx_removed_source}/managed-was-active" && ! -f "${nginx_removed_source}/direct-was-active" ]]
    return
  fi
  [[ -f "${rollback_dir}/managed-before" && ! -f "${rollback_dir}/managed-was-active" && ! -f "${rollback_dir}/legacy-was-active" && ! -f "${rollback_dir}/direct-was-active" ]]
}
restore_rollback() {
  [[ -d "${rollback_dir}" ]] || { printf 'Nginx rollback has no current point; runtime left unchanged.\n'; return 0; }
  nginx_security_assert_point
  [[ ! -f "${rollback_dir}/restored" ]] || return 0
  if [[ -f "${rollback_dir}/snapshot-ready" && -f "${rollback_dir}/control-original-sha256" &&
        ! -f "${rollback_dir}/files-prepared" && ! -e "${rollback_dir}/install" ]]; then
    # A native service may refuse a stop. Nothing has been renamed yet: do not
    # unlink/re-extract its live executable or controls merely to recover a
    # failed request that left the original installation intact.
    [[ "$(nginx_security_fingerprint)" == "$(cat "${rollback_dir}/control-original-sha256")" ]] ||
      die 'NGINX_CONTROL_CHANGED: original controls changed before cutover; recovery point preserved.'
    if [[ -f "${rollback_dir}/managed-was-active" || -f "${rollback_dir}/legacy-was-active" || -f "${rollback_dir}/direct-was-active" ]]; then
      if ! nginx_is_running; then start_nginx; fi
      nginx_security_live
    else
      ! nginx_is_running || die 'NGINX_ACTIVE_STATE_CHANGED: original stopped runtime was started outside this task.'
    fi
    rm -rf -- "${rollback_dir}"
    printf 'Nginx original controls retained: no cutover occurred.\n'
    return 0
  fi
  restore_rollback_legacy
  if [[ -f "${rollback_dir}/snapshot-ready" ]]; then
    if [[ -f "${rollback_dir}/managed-was-active" || -f "${rollback_dir}/legacy-was-active" || -f "${rollback_dir}/direct-was-active" ]]; then nginx_security_live; fi
  fi
  rm -rf -- "${rollback_dir}"
}
nginx_security_action_exit() {
  local code="$?"
  trap - EXIT INT TERM
  if [[ "${code}" != 0 && -d "${rollback_dir}" && -f "${rollback_dir}/task-id" && "$(cat "${rollback_dir}/task-id")" == "${ONEINSTACK_TASK_ID:-}" ]]; then
    if nginx_security_after; then
      (restore_rollback) || printf 'ERROR: NGINX_RECOVERY_FAILED: original owned point retained; inspect and retry the original task.\n' >&2
    else
      printf 'ERROR: NGINX_RECOVERY_IDENTITY_UNAVAILABLE: original point retained for inspection.\n' >&2
    fi
  fi
  if [[ "${php_probe:-}" == "${web_root}/default/.oneinstack-php-probe-"* ]]; then rm -f -- "${php_probe}"; fi
  [[ -z "${work_dir:-}" || ! -d "${work_dir}" ]] || rm -rf -- "${work_dir}"
  exit "${code}"
}
nginx_security_trap() {
  trap nginx_security_action_exit EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
}
