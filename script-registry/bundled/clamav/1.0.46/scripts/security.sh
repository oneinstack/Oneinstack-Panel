#!/usr/bin/env bash
# Sourced by common.sh. Native security updates preserve the installed control
# plane; vendor packages are never blindly downgraded during recovery.
# shellcheck disable=SC2034,SC2154
security_point="${state_dir}/security-point"
security_pending="${state_dir}/security-pending"
security_lock_held=false
security_entry="$(basename -- "${BASH_SOURCE[2]:-unknown}")"

security_version_allowed() {
  local version="$1" patch
  [[ "${version}" =~ ^1\.(4|5)\.(0|[1-9][0-9]{0,4})$ ]] || return 1
  patch="${version##*.}"
  case "${version}" in 1.4.*) ((10#${patch} >= 7));; 1.5.*) ((10#${patch} >= 5));; esac
}

security_action_lock() {
  [[ "${security_lock_held}" != true ]] || return 0
  validate_path "${state_root}" ONEINSTACK_COMPONENT_STATE
  [[ ! -L "${state_root}" && ! -L "${state_dir}" ]] || die 'CLAMAV_STATE_UNSAFE: component state cannot be a symlink.'
  case "${state_root}" in /etc|/etc/*|/usr|/usr/*|/run|/run/*|/proc|/proc/*|/sys|/sys/*|/dev|/dev/*|/var/lib|/var/lib/oneinstack|/var/lib/clamav|/var/lib/clamav/*) die 'CLAMAV_STATE_UNSAFE: component state overlaps system or database paths.';; esac
  if [[ "${security_entry}" == status.sh ]]; then
    if [[ -f "${state_dir}/action.lock" && ! -L "${state_dir}/action.lock" ]]; then
      exec 9<"${state_dir}/action.lock"
      flock -s -w 3 9 || die 'CLAMAV_ACTION_BUSY: status cannot read an in-flight mutation.'
    fi
    return 0
  fi
  command -v flock >/dev/null 2>&1 || die 'CLAMAV_LOCK_UNAVAILABLE: flock is required.'
  install -d -m 0750 -- "${state_dir}"
  [[ ! -L "${state_dir}/action.lock" ]] || die 'CLAMAV_STATE_UNSAFE: action lock is a symlink.'
  exec 9>"${state_dir}/action.lock"
  flock -w 30 9 || die 'CLAMAV_ACTION_BUSY: another component action is running.'
  security_lock_held=true
  if [[ -e "${state_dir}/uninstall-data-point" || -L "${state_dir}/uninstall-data-point" ]]; then
    case "${security_entry}" in uninstall.sh|status.sh) ;; *) die 'CLAMAV_UNINSTALL_PENDING: retry the original uninstall task; preserved data is still owned by that task.';; esac
  fi
  if [[ -e "${security_pending}" || -e "${security_point}" || -L "${security_pending}" || -L "${security_point}" ]]; then
    case "${security_entry}" in verify.sh|rollback.sh|status.sh) ;; *) die 'CLAMAV_RECOVERY_PENDING: verify or recover the original unfinished task before another mutation.';; esac
  fi
}

declare -a security_package_specs=()

security_validate_repository_candidate() {
  local phase="${1:-precheck}" package candidate version engine_version='' name release arch epoch
  [[ "${install_mode}" == center ]] || return 0
  security_package_specs=()
  case "${package_manager}" in
    apt)
      for package in "${runtime_packages[@]}"; do
        candidate="$(apt-cache policy "${package}" | awk '$1=="Candidate:" && !seen {print $2; seen=1}')"
        version="${candidate#*:}"; version="${version%%+*}"; version="${version%%-*}"
        security_version_allowed "${version}" || die "CLAMAV_SECURITY_REPOSITORY_UNQUALIFIED: configured native ${package} candidate ${candidate:-none} does not meet ClamAV1.4.7/1.5.5. A vendor backport needs separate official qualification."
        [[ -z "${engine_version}" || "${engine_version}" == "${version}" ]] || die 'CLAMAV_SECURITY_REPOSITORY_UNQUALIFIED: native runtime candidates select different upstream engine versions.'
        engine_version="${version}"
        security_package_specs+=("${package}=${candidate}")
      done
      ;;
    dnf)
      if [[ "${phase}" == precheck && -n "${repository_bootstrap_profile}" ]] && ! online_runtime_packages_available; then
        printf 'security_candidate_requires_repository_bootstrap=true\n'
        return 0
      fi
      # Re-query after the existing signed repository bootstrap, then pin exact
      # native NEVRAs. Do not let best=False fall back to an unsafe old engine.
      for package in "${runtime_packages[@]}"; do
        candidate="$(run_online_package_manager -q repoquery --latest-limit 1 --archlist=x86_64,noarch --qf '%{name}|%{version}|%{release}|%{arch}|%{epoch}' "${package}" | LC_ALL=C sort -u)" || die 'CLAMAV_SECURITY_REPOSITORY_UNQUALIFIED: native repository candidate query failed.'
        [[ -n "${candidate}" && "${candidate}" != *$'\n'* ]] || die 'CLAMAV_SECURITY_REPOSITORY_UNQUALIFIED: native repository candidate is absent or ambiguous.'
        IFS='|' read -r name version release arch epoch <<<"${candidate}"
        [[ "${name}" == "${package}" && ( "${arch}" == x86_64 || "${arch}" == noarch ) && "${release}" =~ ^[A-Za-z0-9._+~^-]+$ ]] || die 'CLAMAV_SECURITY_REPOSITORY_UNQUALIFIED: native repository package identity differs from the selected profile.'
        [[ "${epoch}" != '(none)' ]] || epoch=0
        [[ "${epoch}" =~ ^[0-9]+$ ]] || die 'CLAMAV_SECURITY_REPOSITORY_UNQUALIFIED: native repository epoch is invalid.'
        security_version_allowed "${version}" || die "CLAMAV_SECURITY_REPOSITORY_UNQUALIFIED: native ${package} candidate ${version} does not meet ClamAV1.4.7/1.5.5. Vendor backports require separate official qualification."
        [[ -z "${engine_version}" || "${engine_version}" == "${version}" ]] || die 'CLAMAV_SECURITY_REPOSITORY_UNQUALIFIED: native runtime candidates select different upstream engine versions.'
        engine_version="${version}"
        security_package_specs+=("${name}-${epoch}:${version}-${release}.${arch}")
      done
      ;;
    # Other historical native branches are outside this candidate manifest;
    # their actual runtime still has the existing post-install security check.
  esac
}

# Inspect actual native package headers before a package transaction, including
# the shared engine library. Bundle labels and a healthy old engine are not a
# substitute for a fixed runtime. Vendor backports require separate evidence.
security_validate_offline_versions() {
  local package_root="$1" file name version runtime expected engine_version=''
  while IFS= read -r -d '' file; do
    case "${package_manager}:${file}" in
      apt:*.deb)
        name="$(dpkg-deb -f "${file}" Package)" || die 'OFFLINE_PACKAGE_INVALID: cannot read DEB identity.'
        version="$(dpkg-deb -f "${file}" Version)" || die 'OFFLINE_PACKAGE_INVALID: cannot read DEB version.'
        version="${version#*:}"; version="${version%%+*}"; version="${version%%-*}"
        ;;
      dnf:*.rpm|yum:*.rpm|zypper:*.rpm)
        name="$(rpm -qp --qf '%{NAME}' "${file}")" || die 'OFFLINE_PACKAGE_INVALID: cannot read RPM identity.'
        version="$(rpm -qp --qf '%{VERSION}' "${file}")" || die 'OFFLINE_PACKAGE_INVALID: cannot read RPM version.'
        ;;
      *) die 'OFFLINE_PACKAGE_INVALID: package format differs from the native profile.';;
    esac
    runtime=false
    for expected in "${runtime_packages[@]}"; do [[ "${name}" != "${expected}" ]] || runtime=true; done
    case "${name}" in clamav-lib|clamav1.4-lib|libclamav[0-9]*) runtime=true;; esac
    [[ "${runtime}" == true ]] || continue
    security_version_allowed "${version}" || die "CLAMAV_OFFLINE_SECURITY_UPDATE_REQUIRED: ${name} ${version} does not meet the qualified ClamAV1.4.7/1.5.5 baseline."
    [[ -z "${engine_version}" || "${engine_version}" == "${version}" ]] || die 'CLAMAV_OFFLINE_ENGINE_VERSION_MISMATCH: native runtime and shared engine packages must select one upstream engine version.'
    engine_version="${version}"
  done < <(find "${package_root}" -maxdepth 1 -type f \( -name '*.deb' -o -name '*.rpm' \) -print0)
  [[ -n "${engine_version}" ]] || die 'CLAMAV_OFFLINE_SECURITY_UPDATE_REQUIRED: no qualified native engine package was found.'
}

security_validate_runtime() {
  local binary output version owner expected matched signature
  security_version_allowed "$(runtime_engine_version)" || die 'CLAMAV_SECURITY_UPDATE_REQUIRED: native runtime must be ClamAV1.4.7+ or1.5.5+ within its qualified branch.'
  for binary in "$(command -v clamscan)" "${clamd_binary}" "${clamdscan_binary}" "${freshclam_binary}" "${sigtool_binary}"; do
    [[ -f "${binary}" && ! -L "${binary}" && -x "${binary}" ]] || die 'CLAMAV_NATIVE_IDENTITY_REQUIRED: runtime executable is not a native regular file.'
    case "${package_manager}" in
      apt) owner="$(dpkg-query -S "${binary}" 2>/dev/null | sed -n 's/: .*//p' | head -n1)"; owner="${owner%%:*}";;
      *) owner="$(rpm -qf --qf '%{NAME}' "${binary}" 2>/dev/null)";;
    esac
    matched=false
    for expected in "${runtime_packages[@]}"; do [[ "${owner}" != "${expected}" ]] || matched=true; done
    [[ "${matched}" == true ]] || die 'CLAMAV_NATIVE_IDENTITY_REQUIRED: runtime executable is outside the selected native package profile.'
    if [[ "${system_id}:${system_version%%.*}" == rocky:9 ]]; then
      signature="$(rpm -q --qf '%{RSAHEADER:pgpsig}|%{SIGPGP:pgpsig}' "${owner}")" || die 'CLAMAV_NATIVE_SIGNATURE_REQUIRED: native package signature metadata is unavailable.'
      [[ "${signature,,}" == *'key id 8a3872bf3228467c'* ]] || die 'CLAMAV_NATIVE_SIGNATURE_REQUIRED: the native Rocky9 ClamAV executable package is outside the pinned EPEL9 signing profile.'
    fi
    output="$("${binary}" --version 2>/dev/null)" || die 'CLAMAV_RUNTIME_UNAVAILABLE: version probe failed.'
    version="$(sed -nE 's/^ClamAV ([0-9]+(\.[0-9]+){1,3}).*/\1/p' <<<"${output}" | head -n1)"
    [[ "${version}" == "$(runtime_engine_version)" ]] || die 'CLAMAV_RUNTIME_VERSION_MISMATCH: native tools do not share the security engine version.'
  done
}

security_validate_live_native() {
  local pid context
  security_validate_runtime
  pid="$(systemctl_property "${service_name}.service" MainPID)"
  [[ "${pid}" =~ ^[1-9][0-9]*$ && -r "/proc/${pid}/exe" ]] || die 'CLAMAV_LIVE_IDENTITY_UNAVAILABLE: managed daemon PID is unavailable.'
  cmp -s -- "/proc/${pid}/exe" "${clamd_binary}" || die 'CLAMAV_DAEMON_RESTART_REQUIRED: running daemon executable differs from the installed security binary.'
  if grep -E 'libclamav.*\(deleted\)' "/proc/${pid}/maps" >/dev/null; then die 'CLAMAV_DAEMON_RESTART_REQUIRED: running daemon still maps a replaced engine library.'; fi
  if [[ "${system_id}:${system_version%%.*}" == rocky:9 ]] && selinux_is_enforcing; then
    context="$(tr -d '\000' <"/proc/${pid}/attr/current")" || die 'CLAMAV_SELINUX_IDENTITY_UNAVAILABLE: managed daemon security context is unavailable.'
    [[ "${context}" == system_u:system_r:antivirus_t:s0 ]] || die 'CLAMAV_SELINUX_IDENTITY_MISMATCH: native daemon is outside the qualified antivirus domain.'
  fi
}

security_task_id() {
  [[ "${ONEINSTACK_TASK_ID:-}" =~ ^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$ ]] || die 'CLAMAV_TASK_ID_REQUIRED: use the original Panel task identity.'
}

security_owner() {
  security_task_id
  [[ ! -L "${security_point}" && ! -L "${security_pending}" && -f "${security_point}/task-id" && -f "${security_pending}" && "$(cat "${security_point}/task-id")" == "${ONEINSTACK_TASK_ID}" && "$(cat "${security_pending}")" == "${ONEINSTACK_TASK_ID}" ]] || die 'CLAMAV_RECOVERY_OWNERSHIP_MISMATCH: point belongs to another task or is incomplete.'
}

security_control_paths() {
  local path
  for path in "${config_dir}" "/etc/systemd/system/${service_name}.service" "/etc/systemd/system/${service_name}.service.d" "/etc/systemd/system/${update_service_name}.service" "/etc/systemd/system/${update_service_name}.service.d" "/etc/systemd/system/${update_timer_name}" "/etc/systemd/system/${update_timer_name}.d"; do
    [[ ! -e "${path}" && ! -L "${path}" ]] || printf '%s\0' "${path#/}"
  done
  while IFS= read -r -d '' path; do
    case "${path##*/}" in action.lock|security-pending) continue;; esac
    printf '%s\0' "${path#/}"
  done < <(find "${state_dir}" -maxdepth 1 -type f -print0 | LC_ALL=C sort -z)
}

security_require_backup_format() {
  local help
  help="$(tar --help)" || die 'CLAMAV_BACKUP_FORMAT_UNSUPPORTED: GNU tar capability probe failed.'
  [[ "${help}" == *'--acls'* && "${help}" == *'--xattrs'* && "${help}" == *'--selinux'* && "${help}" == *'--pax-option'* ]] || die 'CLAMAV_BACKUP_FORMAT_UNSUPPORTED: extended ACL, xattr and SELinux metadata preservation requires a capable native GNU tar.'
  command -v mountpoint >/dev/null 2>&1 || die 'CLAMAV_BACKUP_FORMAT_UNSUPPORTED: native mountpoint is required to protect control roots.'
}

security_tar() {
  tar --acls --xattrs --selinux --format=posix \
    --pax-option='exthdr.name=%d/PaxHeaders/%f,delete=atime,delete=ctime' "$@"
}

security_control_roots_safe() {
  local path mounted
  while IFS= read -r -d '' path; do
    [[ -d "/${path}" && ! -L "/${path}" ]] || continue
    mounted="$(find "/${path}" -type d -exec mountpoint -q -- '{}' \; -print -prune)" || die 'CLAMAV_CONTROL_PATH_UNQUALIFIED: cannot inspect the control tree.'
    [[ -z "${mounted}" ]] || die 'CLAMAV_MOUNTED_CONTROL_PATH: control roots or their children are mounted; recovery must not remove another filesystem.'
  done < <(security_control_paths)
}

security_fingerprint() {
  local path
  # One deterministic archive includes full control metadata for files as well
  # as directories. PAX atime/ctime and process-dependent header names are not
  # content identity; ACLs, xattrs and SELinux contexts remain part of it.
  while IFS= read -r -d '' path; do
    if [[ -d "/${path}" && ! -L "/${path}" ]]; then
      (cd / && find "${path}" -print0)
    else printf '%s\0' "${path}"; fi
  done < <(security_control_paths) | LC_ALL=C sort -z | security_tar -C / --null --no-recursion --numeric-owner -T - -cf -
}

security_restore_control() {
  local path
  security_require_backup_format
  security_control_roots_safe
  while IFS= read -r -d '' path; do rm -rf -- "/${path}" || return 1; done < <(security_control_paths)
  security_tar -C / -xpf "${security_point}/control-before.tar" || return 1
}

security_require_offline_updates_paused() {
  [[ "${install_mode}" == offline ]] || return 0
  local unit
  for unit in "${update_timer_name}" "${update_service_name}.service" clamav-freshclam.service clamav-freshclam.timer freshclam.service freshclam.timer; do
    ! systemctl is-active --quiet "${unit}" || die 'CLAMAV_OFFLINE_UPDATE_POLICY_CONFLICT: pause existing database update services/timers before an offline action.'
  done
}

# Vendor RPM/DEB uninstall scripts may remove database files independently of
# our data policy. Preserve the latest data before any package removal. Keep
# the owned archive until the entire uninstall succeeds, so a failed retry
# never replaces it with an already deleted or partially restored directory.
security_uninstall_data_begin() {
  if [[ -e "${state_dir}/uninstall-data-point" || -L "${state_dir}/uninstall-data-point" ]]; then
    [[ "${data_policy}" == preserve ]] || die 'CLAMAV_UNINSTALL_PENDING: cannot change data policy while the original preserve uninstall is unfinished.'
  fi
  [[ "${data_policy}" == preserve ]] || return 0
  security_task_id
  security_require_backup_format
  local point="${state_dir}/uninstall-data-point"
  validate_path "${data_dir}" DATA_DIR
  [[ ! -L "${data_dir}" && ! -L "${point}" ]] || die 'CLAMAV_UNINSTALL_DATA_UNSAFE: preserve symlinked data or recovery paths for manual recovery.'
  if [[ -e "${point}" ]]; then
    [[ -f "${point}/task-id" && "$(cat "${point}/task-id")" == "${ONEINSTACK_TASK_ID}" ]] || die 'CLAMAV_UNINSTALL_OWNERSHIP_MISMATCH: retry the original uninstall task.'
    if [[ -f "${point}/complete" ]]; then
      [[ ! -f "${point}/data-absent" ]] || return 0
      (cd -- "${point}" && sha256sum --check --strict data.sha256) >/dev/null || die 'CLAMAV_UNINSTALL_BACKUP_CHANGED: preserve the original point for recovery.'
      return 0
    fi
    [[ ! -e "${point}/removal-started" ]] || die 'CLAMAV_UNINSTALL_BACKUP_INCOMPLETE: original data recovery requires inspection.'
  else
    install -d -m 0700 -- "${point}"
    printf '%s\n' "${ONEINSTACK_TASK_ID}" >"${point}/task-id"
  fi
  security_stop_services || die 'CLAMAV_STOP_FAILED: database backup and package removal have not begun.'
  if [[ -d "${data_dir}" ]]; then
    security_tar -C "${data_dir}" -cpf "${point}/data.tar.partial" . || die 'CLAMAV_UNINSTALL_BACKUP_FAILED: packages preserved; retry the original uninstall.'
    mv -- "${point}/data.tar.partial" "${point}/data.tar"
    (cd -- "${point}" && sha256sum data.tar >data.sha256)
  else
    : >"${point}/data-absent"
    : >"${point}/data.sha256"
  fi
  : >"${point}/complete"
}

security_uninstall_data_restore() {
  [[ "${data_policy}" == preserve ]] || return 0
  local point="${state_dir}/uninstall-data-point"
  [[ -f "${point}/complete" && -f "${point}/task-id" && "$(cat "${point}/task-id")" == "${ONEINSTACK_TASK_ID}" ]] || die 'CLAMAV_UNINSTALL_OWNERSHIP_MISMATCH: original database point is incomplete or owned by another task.'
  [[ ! -L "${data_dir}" ]] || die 'CLAMAV_UNINSTALL_DATA_UNSAFE: data path changed during uninstall; original archive retained.'
  if [[ -f "${point}/data-absent" ]]; then return 0; fi
  (cd -- "${point}" && sha256sum --check --strict data.sha256) >/dev/null || die 'CLAMAV_UNINSTALL_BACKUP_CHANGED: original data archive retained.'
  install -d -- "${data_dir}"
  security_tar -C "${data_dir}" -xpf "${point}/data.tar" || die 'CLAMAV_UNINSTALL_DATA_RESTORE_FAILED: original data archive retained; retry original uninstall.'
}

# Package transactions may reset the package-owned database directory without
# changing any signature files. Preserve that directory's own metadata only.
security_data_directory_fingerprint() {
  # Database updates legitimately change the directory mtime. Attribute guards
  # must not treat those updates as an administrator permission change.
  security_tar --xattrs-include='*' --no-recursion --numeric-owner --mtime='@0' \
    -C "${data_dir}" -cpf - . | sha256sum | awk '{print $1}'
}

security_data_directory_metadata() {
  local action="$1" prefix="${security_point}/data-directory" expected
  case "${action}" in snapshot|restore|check) ;; *) die 'CLAMAV_DATA_METADATA_INVALID: unsupported metadata action.';; esac
  if [[ "${action}" != snapshot && ! -e "${prefix}.required" && ! -e "${prefix}.tar" ]]; then
    # Historical task points do not contain a directory metadata snapshot.
    return 0
  fi
  security_owner
  validate_path "${data_dir}" DATA_DIR
  [[ -d "${data_dir}" && ! -L "${data_dir}" ]] || die 'CLAMAV_DATA_DIRECTORY_CHANGED: preserve the original task; database directory is missing or symlinked.'
  if [[ "${action}" == snapshot ]]; then
    printf '%s\n' "${data_dir}" >"${prefix}.path"
    stat -c '%d:%i' -- "${data_dir}" >"${prefix}.identity"
    security_tar --xattrs-include='*' --no-recursion -C "${data_dir}" -cpf "${prefix}.tar" .
    (cd -- "${security_point}" && sha256sum data-directory.tar >data-directory.sha256)
    security_data_directory_fingerprint >"${prefix}.before"
    : >"${prefix}.required"
    return 0
  fi
  [[ -f "${prefix}.required" && -f "${prefix}.tar" && -f "${prefix}.path" && -f "${prefix}.identity" && -f "${prefix}.before" && -f "${prefix}.sha256" ]] || die 'CLAMAV_DATA_METADATA_INCOMPLETE: preserve the original task metadata point.'
  [[ "$(cat "${prefix}.path")" == "${data_dir}" && "$(stat -c '%d:%i' -- "${data_dir}")" == "$(cat "${prefix}.identity")" ]] || die 'CLAMAV_DATA_DIRECTORY_CHANGED: database path or identity differs from the original task.'
  (cd -- "${security_point}" && sha256sum --check --strict data-directory.sha256) >/dev/null || die 'CLAMAV_DATA_METADATA_CHANGED: preserve the original directory metadata archive.'
  if [[ "${action}" == restore && ! -f "${prefix}.restored" ]]; then
    security_tar --xattrs-include='*' -C "${data_dir}" -xpf "${prefix}.tar" || die 'CLAMAV_DATA_METADATA_RESTORE_FAILED: original directory metadata remains in the task recovery point.'
    security_data_directory_fingerprint >"${prefix}.restored"
  fi
  expected="${prefix}.before"
  [[ ! -f "${prefix}.restored" ]] || expected="${prefix}.restored"
  [[ "$(security_data_directory_fingerprint)" == "$(cat "${expected}")" ]] || die 'CLAMAV_DATA_DIRECTORY_CHANGED: database directory attributes changed outside the original task; recovery point preserved.'
  [[ "${action}" != restore || "$(cat "${prefix}.restored")" == "$(cat "${prefix}.before")" ]] || die 'CLAMAV_DATA_METADATA_RESTORE_FAILED: restored directory attributes differ from the original snapshot.'
}

security_point_begin() {
  local kind="$1" unit
  security_task_id
  security_require_backup_format
  security_control_roots_safe
  [[ ! -e "${security_pending}" && ! -e "${security_point}" ]] || die 'CLAMAV_RECOVERY_PENDING: an unfinished task exists.'
  (umask 077; set -o noclobber; printf '%s\n' "${ONEINSTACK_TASK_ID}" >"${security_pending}") || die 'CLAMAV_RECOVERY_PENDING: transaction reservation exists.'
  install -d -m 0700 "${security_point}"
  printf '%s\n' "${ONEINSTACK_TASK_ID}" >"${security_point}/task-id"
  printf '%s\n' "${kind}" >"${security_point}/kind"
  security_control_paths >"${security_point}/control-paths"
  security_tar -C / --null -T "${security_point}/control-paths" -cpf "${security_point}/control-before.tar"
  for unit in "${service_name}.service" "${update_service_name}.service" "${update_timer_name}"; do
    systemctl is-active --quiet "${unit}" && : >"${security_point}/${unit}.active"
    systemctl is-enabled --quiet "${unit}" && : >"${security_point}/${unit}.enabled"
  done
  case "${kind}" in fresh-native|managed-native)
    [[ -e "${data_dir}" ]] || : >"${security_point}/new-data-dir"
    [[ -e "${log_dir}" ]] || : >"${security_point}/new-log-dir"
    [[ -e "${runtime_dir}" ]] || : >"${security_point}/new-runtime-dir"
    ;;
  esac
  [[ "${kind}" != managed-native ]] || security_data_directory_metadata snapshot
  : >"${security_point}/metadata-ready"
}

security_stop_services() {
  local unit
  for unit in "${update_timer_name}" "${update_service_name}.service" "${service_name}.service"; do
    if [[ "$(systemctl_property "${unit}" LoadState)" != not-found ]]; then
      systemctl stop "${unit}" || return 1
      ! systemctl is-active --quiet "${unit}" || return 1
    fi
  done
}

security_restore_unit_states() {
  local unit
  systemctl daemon-reload || return 1
  for unit in "${service_name}.service" "${update_service_name}.service" "${update_timer_name}"; do
    [[ "$(systemctl_property "${unit}" LoadState)" != not-found ]] || continue
    if [[ -f "${security_point}/${unit}.enabled" ]]; then systemctl enable "${unit}" || return 1; else systemctl disable "${unit}" || return 1; fi
    if [[ -f "${security_point}/${unit}.active" ]] && ! systemctl is-active --quiet "${unit}"; then systemctl start "${unit}" || return 1; fi
  done
}

security_point_finished() {
  security_owner
  security_fingerprint | sha256sum | awk '{print $1}' >"${security_point}/control-after-sha256"
}

security_commit() {
  security_owner
  security_data_directory_metadata check
  [[ -f "${security_point}/control-after-sha256" && "$(security_fingerprint | sha256sum | awk '{print $1}')" == "$(cat "${security_point}/control-after-sha256")" ]] || die 'CLAMAV_CONTROL_CHANGED: state/config/unit changed before verification; recovery point preserved.'
  rm -f -- "${runtime_acl_transaction_file}"
  rm -rf -- "${security_point}"
  rm -f -- "${security_pending}"
}

security_restore() {
  security_owner
  [[ -f "${security_point}/metadata-ready" ]] || die 'CLAMAV_RECOVERY_INCOMPLETE: metadata snapshot did not finish; point preserved.'
  local kind
  kind="$(cat "${security_point}/kind")"
  local expected_control="${security_point}/control-after-sha256"
  [[ ! -f "${security_point}/control-recovered-sha256" ]] || expected_control="${security_point}/control-recovered-sha256"
  if [[ -f "${expected_control}" ]]; then
    [[ "$(security_fingerprint | sha256sum | awk '{print $1}')" == "$(cat "${expected_control}")" ]] || die 'CLAMAV_CONTROL_CHANGED: state/config/unit changed outside the original task; point preserved.'
  fi
  offline_native_masks_end || return 1
  if [[ -f "${security_point}/mutations-started" && ! -f "${security_point}/control-recovered-sha256" ]]; then
    security_stop_services || return 1
    selinux_native_remove_rules "${security_point}/selinux-new-rules" || return 1
    case "${kind}" in
      fresh-native) rollback_installation || return 1; security_restore_control || return 1;;
      fresh-container)
        container_remove_managed || return 1
        restore_external_state || return 1
        # Retain downloaded signature data on a failed first installation. Never
        # delete an existing database or another user's files during recovery.
        security_restore_control || return 1
        ;;
      managed-native|managed-container)
        security_restore_control || return 1
        [[ "${kind}" != managed-native ]] || printf 'WARNING: Native vendor package updates are preserved during control-plane rollback; verify the actual engine version before further actions.\n' >&2
        ;;
      *) die 'CLAMAV_RECOVERY_UNQUALIFIED: unknown recovery kind; point preserved.';;
    esac
    if [[ "${kind}" == managed-native ]]; then
      persisted_data_dir
      security_data_directory_metadata restore || return 1
    fi
    security_restore_unit_states || return 1
  else
    if [[ "${kind}" == managed-native ]]; then
      persisted_data_dir
      security_data_directory_metadata check || return 1
    fi
    security_restore_unit_states || return 1
  fi
  # A Type=simple unit can be active while the signature database is still
  # loading. Retain the owned recovery point until an originally active native
  # daemon answers its actual Unix socket, rather than reporting early success.
  security_fingerprint | sha256sum | awk '{print $1}' >"${security_point}/control-recovered-sha256" || return 1
  if [[ "${kind}" == managed-native && -f "${security_point}/${service_name}.service.active" ]]; then
    # Standalone rollback starts with empty probe globals. Load the restored
    # state before PING, as install/verify already do in their own processes.
    load_managed_state
    wait_for_healthy || { printf 'ERROR: CLAMAV_RECOVERY_NOT_READY: restored native daemon is not yet healthy; original owned recovery point retained.\n' >&2; return 1; }
  fi
  rm -rf -- "${security_point}" || return 1
  rm -f -- "${security_pending}" || return 1
}

security_install_exit() {
  local code="$?"
  trap - EXIT INT TERM
  if [[ "${code}" != 0 ]]; then
    security_restore || printf 'ERROR: CLAMAV_RECOVERY_FAILED: original owned point retained; diagnose and retry the original task.\n' >&2
  fi
  exit "${code}"
}

security_native_upgrade() {
  local saved_mode="${install_mode}"
  # load_managed_state restores the old installation source; retain this new
  # task's verified source when loading persistent settings and data paths.
  load_managed_state
  install_mode="${saved_mode}"
  [[ -f "${clamd_config}" && -f "${freshclam_config}" && -f "${settings_file}" ]] || die 'CLAMAV_REPAIR_REQUIRED: managed configuration is incomplete; preserve it for explicit recovery.'
  [[ "${install_mode}" != offline || "$(current_update_mode)" == manual ]] || die 'CLAMAV_OFFLINE_UPDATE_POLICY_CONFLICT: pause automatic database updates using the existing configuration action before an offline security upgrade.'
  security_point_begin managed-native
  trap security_install_exit EXIT
  trap 'exit 130' INT
  trap 'exit 143' TERM
  security_stop_services || die 'CLAMAV_STOP_FAILED: no runtime packages or configuration have been changed.'
  : >"${security_point}/mutations-started"
  [[ ! -f "${package_ownership_file}" ]] || cp -a "${package_ownership_file}" "${security_point}/previous-owned-packages"
  install_packages
  if [[ -f "${security_point}/previous-owned-packages" ]]; then
    cat "${security_point}/previous-owned-packages" "${package_ownership_file}" | awk -F'|' '!seen[$1]++' >"${security_point}/merged-owned-packages"
    install -m 0640 "${security_point}/merged-owned-packages" "${package_ownership_file}"
  fi
  resolve_runtime_identity
  security_validate_runtime
  disable_native_units
  selinux_native_configure
  security_data_directory_metadata restore
  validate_freshclam_config
  validate_database_files "${data_dir}"
  write_runtime_profile
  printf '%s\n' "${package_version}" >"${state_dir}/version"
  # Keep daemon and timer boot/active states, full custom unit/drop-ins and
  # settings. Neither rewrite configuration nor run FreshClam as an upgrade.
  security_restore_unit_states || die 'CLAMAV_SERVICE_RESTORE_FAILED: original enable/active states could not be restored.'
  if [[ -f "${security_point}/${service_name}.service.active" ]]; then wait_for_healthy || die 'SERVICE_NOT_READY: patched daemon did not become healthy.'; security_validate_live_native; fi
  security_point_finished
  trap - EXIT INT TERM
  emit_progress 100 security_upgrade_installed 'ClamAV native security packages updated; configuration/data preserved and owned recovery awaits verify'
}
