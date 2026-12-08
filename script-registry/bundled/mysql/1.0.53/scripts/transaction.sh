#!/usr/bin/env bash
# Sourced by common.sh. Keep recovery points separate from historical SDKs.
mysql_action_lock_fd=""

mysql_task_identity() {
  [[ "${ONEINSTACK_TASK_ID:-}" =~ ^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$ ]] ||
    die "MYSQL_TASK_ID_REQUIRED: Use a controlled task with a stable recovery identity."
  printf '%s\0' schema 2 component mysql package "${package_version:-1.0.53}" \
    task "${ONEINSTACK_TASK_ID}" install "${install_dir}" data "${data_dir}" \
    log "${log_dir}" state "${state_dir}" unit "${unit_file}" config "${config_file}"
}

mysql_guard_control_path() {
  local current="$1" owner mode
  [[ "${current}" == /* && "${current}" != *[$'\n\r\t']* &&
     "${current}" != *'"'* && "${current}" != *'\'* &&
     "${current}" != *'$'* && "${current}" != *'%'* &&
     "$(realpath -m -- "${current}")" == "${current}" ]] ||
    die "MYSQL_CONTROL_PATH_UNSAFE: Select a normalized control path without unit/configuration metacharacters."
  while :; do
    [[ ! -L "${current}" ]] || die "MYSQL_CONTROL_PATH_UNSAFE: A managed control path is a symbolic link."
    if [[ -e "${current}" ]]; then
      owner="$(stat -c '%u' -- "${current}")"; mode="$(stat -c '%a' -- "${current}")"
      [[ "${owner}" == 0 ]] || die "MYSQL_CONTROL_PATH_UNSAFE: Managed control ancestors must be root-owned."
      if (( (8#${mode} & 0022) != 0 && (8#${mode} & 01000) == 0 )); then
        die "MYSQL_CONTROL_PATH_UNSAFE: Managed control ancestors must not be writable by other users."
      fi
    fi
    [[ "${current}" != / ]] || break
    current="$(dirname -- "${current}")"
  done
}

mysql_control_paths() {
  printf '%s\0' "${config_file}" "${unit_file}" "${unit_file}.d"
  local name
  for name in version patch-version install-parameters managed-clients managed-path-acl \
    pending-v2-version pending-v2-patch-version initialized-v2-this-run runtime-data-identity preserved-installation; do
    printf '%s\0' "${state_dir}/${name}"
  done
  if [[ -f "${rollback_dir}/extra-control-paths" ]]; then cat "${rollback_dir}/extra-control-paths"; fi
}

mysql_digest_paths() {
 (
  local root item
  for root in "$@"; do
    printf 'root\0%s\0' "${root}"
    if [[ ! -e "${root}" && ! -L "${root}" ]]; then printf 'absent\0'; continue; fi
    find "${root}" -print0 | LC_ALL=C sort -z | while IFS= read -r -d '' item; do
      printf 'entry\0%s\0' "${item#"${root}"}"
      TZ=UTC LC_ALL=C stat --printf='%f\0%u\0%g\0%y\0' -- "${item}" || exit 1
      getfattr --no-dereference --absolute-names -d -m- --encoding=base64 -- "${item}" || exit 1
      printf '\0'
      if [[ -L "${item}" ]]; then
        readlink -- "${item}" || exit 1; printf '\0'
      else
        getfacl -cp -- "${item}" || exit 1; printf '\0'
        if [[ -f "${item}" ]]; then sha256sum <"${item}" || exit 1; fi
      fi
    done || exit 1
  done
 ) | sha256sum | awk '{print $1}'
}

mysql_controls_digest() {
  local -a paths=(); local item
  while IFS= read -r -d '' item; do paths+=("${item}"); done < <(mysql_control_paths)
  mysql_digest_paths "${paths[@]}"
}

mysql_file_fingerprint() {
  (
    local file="$1"
    [[ -f "${file}" && ! -L "${file}" ]] || exit 1
    TZ=UTC LC_ALL=C stat --printf='%f\0%u\0%g\0%y\0' -- "${file}" || exit 1
    getfacl -cp -- "${file}" || exit 1
    getfattr --no-dereference --absolute-names -d -m- --encoding=base64 -- "${file}" |
      sed '/^# file: /d' || exit 1
    printf '\0'
    sha256sum <"${file}" || exit 1
  ) | sha256sum | awk '{print $1}'
}

mysql_assert_pending_owner() {
  [[ -e "${rollback_dir}" || -L "${rollback_dir}" ]] || return 0
  mysql_guard_control_path "${rollback_dir}"
  [[ -d "${rollback_dir}" && -f "${rollback_dir}/identity" && ! -L "${rollback_dir}/identity" ]] ||
    die "MYSQL_RECOVERY_POINT_UNOWNED: Keep the recovery point and restore it with its original task."
  cmp -s -- "${rollback_dir}/identity" <(mysql_task_identity) ||
    die "MYSQL_RECOVERY_TASK_MISMATCH: Another task owns the pending recovery point."
}

mysql_assert_pending_unchanged() {
  mysql_assert_pending_owner
  [[ -d "${rollback_dir}" ]] || return 0
  [[ -s "${rollback_dir}/expected-controls" && -s "${rollback_dir}/expected-runtime" ]] ||
    die "MYSQL_RECOVERY_UNATTESTED: Preserve the recovery point for manual recovery."
  [[ "$(mysql_controls_digest)" == "$(<"${rollback_dir}/expected-controls")" &&
     "$(mysql_digest_paths "${install_dir}")" == "$(<"${rollback_dir}/expected-runtime")" ]] ||
    die "MYSQL_PENDING_CONTROL_CHANGED: Runtime or controls changed after the owning task's last completed phase; preserve them."
  [[ "$(mysql_systemd_property mysql.service UnitFileState)" == "$(<"${rollback_dir}/expected-boot")" ]] ||
    die "MYSQL_BOOT_POLICY_CHANGED: The pending service boot policy changed externally."
}

mysql_record_pending() {
  [[ -d "${rollback_dir}" ]] || return 0
  mysql_assert_pending_owner
  local temporary
  temporary="$(mktemp "${rollback_dir}/.controls.XXXXXX")"
  mysql_controls_digest >"${temporary}"
  mv -f -- "${temporary}" "${rollback_dir}/expected-controls"
  temporary="$(mktemp "${rollback_dir}/.runtime.XXXXXX")"
  mysql_digest_paths "${install_dir}" >"${temporary}"
  mv -f -- "${temporary}" "${rollback_dir}/expected-runtime"
  mysql_systemd_property mysql.service UnitFileState >"${rollback_dir}/expected-boot"
}

mysql_action_lock() {
  [[ -z "${mysql_action_lock_fd}" ]] || return 0
  require_command flock
  mysql_guard_control_path /run/lock
  local lock=/run/lock/oneinstack-mysql-control.lock
  if [[ ! -e "${lock}" && ! -L "${lock}" ]]; then
    (set -o noclobber; umask 077; : >"${lock}") ||
      die "MYSQL_ACTION_LOCK_UNAVAILABLE: Cannot create the component action lock."
  fi
  mysql_guard_control_path "${lock}"
  exec {mysql_action_lock_fd}<>"${lock}"
  flock -xn "${mysql_action_lock_fd}" || die "MYSQL_ACTION_BUSY: Another component action is running."
  mysql_guard_control_path "${state_dir}"
  mysql_guard_control_path "${install_dir}"
  mysql_guard_control_path "${unit_file}"
  mysql_guard_control_path "${unit_file}.d"
  mysql_guard_control_path "${config_file}"
  mysql_guard_control_path "$(dirname -- "${data_dir}")"
  mysql_guard_control_path "$(dirname -- "${log_dir}")"
  mysql_assert_pending_owner
}

mysql_assert_no_mount_tree() {
  local target="$1" mount_id parent_id device root mount_point remainder
  [[ -r /proc/self/mountinfo ]] || die "MYSQL_MOUNT_STATE_UNAVAILABLE: Cannot inspect native mount boundaries."
  while IFS=' ' read -r mount_id parent_id device root mount_point remainder; do
    mount_point="${mount_point//\\040/ }"
    [[ "${mount_point}" != "${target}" && "${mount_point}" != "${target}/"* ]] ||
      die "MYSQL_MOUNT_BOUNDARY_UNQUALIFIED: Preserve the mounted runtime path and use a separately qualified layout."
  done </proc/self/mountinfo
}

mysql_directory_metadata() {
  (
    local directory="$1"
    [[ -d "${directory}" && ! -L "${directory}" ]] || exit 1
    TZ=UTC LC_ALL=C stat --printf='%f\0%u\0%g\0%y\0' -- "${directory}" || exit 1
    getfacl -cp -- "${directory}" || exit 1
    getfattr --no-dereference --absolute-names -d -m- --encoding=base64 -- "${directory}" | sed '/^# file: /d' || exit 1
  ) | sha256sum | awk '{print $1}'
}

mysql_snapshot_runtime_roots() {
  local directory
  : >"${rollback_dir}/runtime-root-paths"
  : >"${rollback_dir}/runtime-root-identities"
  while IFS= read -r -d '' directory; do
    if [[ -e "${directory}" ]]; then
      [[ -d "${directory}" && ! -L "${directory}" ]] || die "MYSQL_RUNTIME_ROOT_UNSAFE: Preserve the non-directory runtime path."
      printf '%s\0' "${directory}" >>"${rollback_dir}/runtime-root-paths"
      printf '%s\0%s\0%s\0' "${directory}" "$(stat -c '%d:%i' -- "${directory}")" "$(mysql_directory_metadata "${directory}")" >>"${rollback_dir}/runtime-root-identities"
    else printf '%s\0absent\0absent\0' "${directory}" >>"${rollback_dir}/runtime-root-identities"; fi
  done < <(printf '%s\0' "${data_dir}" "${log_dir}" | LC_ALL=C sort -zu)
  tar --no-recursion --acls --xattrs --selinux --numeric-owner --format=pax --pax-option=delete=atime,delete=ctime \
    --absolute-names -cpf "${rollback_dir}/runtime-roots.tar" --null -T "${rollback_dir}/runtime-root-paths"
  sha256sum "${rollback_dir}/runtime-roots.tar" | awk '{print $1}' >"${rollback_dir}/runtime-roots.sha256"
}

mysql_restore_runtime_root_metadata() {
  local directory identity metadata
  [[ -f "${rollback_dir}/runtime-root-identities" ]] || return 0
  [[ "$(sha256sum "${rollback_dir}/runtime-roots.tar" | awk '{print $1}')" == "$(<"${rollback_dir}/runtime-roots.sha256")" ]] ||
    die "MYSQL_ROOT_METADATA_ARCHIVE_INVALID: Preserve the recovery point for manual review."
  while IFS= read -r -d '' directory && IFS= read -r -d '' identity && IFS= read -r -d '' metadata; do
    [[ "${identity}" == absent ]] && continue
    [[ -d "${directory}" && ! -L "${directory}" && "$(stat -c '%d:%i' -- "${directory}")" == "${identity}" ]] ||
      die "MYSQL_RUNTIME_ROOT_IDENTITY_CHANGED: Preserve the replaced directory and the recovery point."
  done <"${rollback_dir}/runtime-root-identities"
  tar --acls --xattrs --selinux --same-owner --same-permissions --numeric-owner --absolute-names -xpf "${rollback_dir}/runtime-roots.tar"
  while IFS= read -r -d '' directory && IFS= read -r -d '' identity && IFS= read -r -d '' metadata; do
    [[ "${identity}" == absent ]] && continue
    [[ "$(mysql_directory_metadata "${directory}")" == "${metadata}" ]] ||
      die "MYSQL_RUNTIME_ROOT_METADATA_MISMATCH: Keep the recovery point for manual review."
  done <"${rollback_dir}/runtime-root-identities"
}

mysql_new_transaction_guard() {
  has_systemd || die "MYSQL_INIT_SYSTEM_UNSUPPORTED: This upgrade path requires a real systemd host."
  mysql_task_identity >/dev/null
  mysql_guard_control_path "${state_dir}"
  mysql_guard_control_path "${install_dir}"
  mysql_guard_control_path "${unit_file}"
  mysql_guard_control_path "${unit_file}.d"
  mysql_guard_control_path "${config_file}"
  [[ ! -e "${state_dir}/rollback" && ! -L "${state_dir}/rollback" ]] ||
    die "MYSQL_LEGACY_RECOVERY_PENDING: Complete the previous package's recovery before upgrading."
  [[ ! -e "${rollback_dir}" && ! -L "${rollback_dir}" ]] ||
    die "MYSQL_RECOVERY_PENDING: Complete or restore the pending task before a new installation."
  mysql_assert_no_mount_tree "${install_dir}"
  local path preserved=""
  preserved="$(mysql_preserved_directory)" || { [[ ! -e "${state_dir}/preserved-installation" && ! -L "${state_dir}/preserved-installation" ]] || die "MYSQL_PRESERVED_STATE_INVALID: Preserve the retained installation reference."; }
  [[ -z "${preserved}" ]] || mysql_assert_preserved_available "${preserved}"
  for path in "${data_dir}" "${log_dir}" "${state_dir}"; do
    [[ "${path}" != "${install_dir}" && "${path}" != "${install_dir}/"* && "${install_dir}" != "${path}/"* ]] ||
      die "MYSQL_LAYOUT_UNQUALIFIED: Data, logs and component state must be outside the replaceable program prefix."
  done
  if [[ -e "${install_dir}" && ! -f "${state_dir}/version" ]]; then
    [[ -d "${install_dir}" && -z "$(find "${install_dir}" -mindepth 1 -maxdepth 1 -print -quit)" ]] ||
      die "MYSQL_RUNTIME_UNOWNED: The target prefix has no managed installation state."
  fi
  for path in "${data_dir}" "${log_dir}"; do
    [[ ! -L "${path}" ]] || die "MYSQL_RUNTIME_ROOT_UNSAFE: Runtime roots must not be symbolic links."
  done
  if [[ ! -f "${state_dir}/version" && -z "${preserved}" ]]; then
    mysql_assert_no_mount_tree "${data_dir}"
    external_mysql_detected && die "MYSQL_EXTERNAL_MIGRATION_UNQUALIFIED: Use a separately qualified migration workflow for an existing external database."
    [[ ! -d "${data_dir}" || -z "$(find "${data_dir}" -mindepth 1 -maxdepth 1 -print -quit)" ]] ||
      die "MYSQL_DATA_UNOWNED: Preserve the existing data and restore its original managed installation first."
  else
    [[ -d "${data_dir}/mysql" ]] || die "MYSQL_MANAGED_DATA_MISSING: Restore the managed data directory before upgrading."
  fi
}

mysql_assert_unit_ownership() {
  local fragment command main_pid unit_user unit_group expected_uid expected_gid actual_uid actual_gid
  fragment="$(mysql_systemd_property mysql.service FragmentPath)" ||
    die "MYSQL_SERVICE_STATE_UNAVAILABLE: Cannot identify the service definition."
  if [[ -f "${state_dir}/version" || -f "${rollback_dir}/identity" ]]; then
    [[ ! -f "${rollback_dir}/identity" ]] || mysql_assert_pending_owner
    [[ "${fragment}" == "${unit_file}" ]] || die "MYSQL_SERVICE_UNOWNED: The active service definition does not belong to this installation."
    command="$(mysql_systemd_property mysql.service ExecStart)" ||
      die "MYSQL_SERVICE_STATE_UNAVAILABLE: Cannot inspect the service executable."
    [[ "${command}" == *"path=${install_dir}/bin/mysqld ;"* ]] ||
      die "MYSQL_SERVICE_UNOWNED: Preserve the service whose executable was changed externally."
    unit_user="$(mysql_systemd_property mysql.service User)" || die "MYSQL_SERVICE_STATE_UNAVAILABLE: Cannot inspect the runtime user."
    unit_group="$(mysql_systemd_property mysql.service Group)" || die "MYSQL_SERVICE_STATE_UNAVAILABLE: Cannot inspect the runtime group."
    expected_uid="$(id -u "${run_user}")" || die "MYSQL_RUNTIME_USER_UNAVAILABLE: The managed runtime user is missing."
    expected_gid="$(getent group "${run_group}" | awk -F: '{print $3}')"
    [[ "${expected_uid}" != 0 && -n "${unit_user}" && -n "${expected_gid}" ]] ||
      die "MYSQL_RUNTIME_USER_UNSAFE: The service requires its configured non-root runtime identity."
    actual_uid="$(id -u "${unit_user}")" || die "MYSQL_SERVICE_UNOWNED: The unit runtime user is unknown."
    if [[ -n "${unit_group}" ]]; then actual_gid="$(getent group "${unit_group}" | awk -F: '{print $3}')"
    else actual_gid="$(id -g "${unit_user}")"; fi
    [[ "${actual_uid}" == "${expected_uid}" && "${actual_gid}" == "${expected_gid}" ]] ||
      die "MYSQL_SERVICE_UNOWNED: The service runtime identity differs from the managed installation."
    main_pid="$(mysql_systemd_property mysql.service MainPID)" || die "MYSQL_SERVICE_STATE_UNAVAILABLE: Cannot inspect the live process."
    if [[ "${main_pid}" != 0 ]] || service_is_active; then
      [[ "${main_pid}" =~ ^[1-9][0-9]*$ &&
         "$(stat -Lc '%d:%i' -- "/proc/${main_pid}/exe")" == "$(stat -c '%d:%i' -- "${install_dir}/bin/mysqld")" ]] ||
        die "MYSQL_SERVICE_UNOWNED: The live process does not match the managed executable."
      [[ "$(awk '/^Uid:/ {print $3}' "/proc/${main_pid}/status")" == "${expected_uid}" ]] ||
        die "MYSQL_SERVICE_UNOWNED: The live process does not use the managed runtime identity."
    fi
  else
    [[ -z "${fragment}" ]] || die "MYSQL_SERVICE_UNOWNED: Use the existing service's qualified recovery workflow."
  fi
}

mysql_retire_point() {
  local outcome="$1" parent="${state_dir}/recovery-history" retired
  mysql_assert_pending_owner
  mysql_guard_control_path "${parent}"
  [[ -d "${parent}" ]] || install -d -m 0700 -- "${parent}"
  retired="$(mktemp -d "${parent}/${ONEINSTACK_TASK_ID}.XXXXXX")"
  printf '%s\n' "${outcome}" >"${rollback_dir}/outcome"
  mv -- "${rollback_dir}" "${retired}/recovery"
}

prepare_rollback() {
  mysql_new_transaction_guard
  require_command getfattr; require_command getfacl; require_command timeout
  mysql_assert_unit_ownership
  [[ -d "${state_dir}" ]] || install -d -m 0750 -- "${state_dir}"
  local parent="${install_dir}" item old_version preserved=""
  preserved="$(mysql_preserved_directory)" || { [[ ! -e "${state_dir}/preserved-installation" && ! -L "${state_dir}/preserved-installation" ]] || die "MYSQL_PRESERVED_STATE_INVALID: Preserve the retained installation reference."; }
  while [[ ! -e "${parent}" ]]; do parent="$(dirname -- "${parent}")"; done
  [[ "$(stat -c '%d' -- "${parent}")" == "$(stat -c '%d' -- "${state_dir}")" ]] ||
    die "MYSQL_RECOVERY_FILESYSTEM_MISMATCH: Program and recovery paths require the same filesystem."
  if [[ -f "${state_dir}/version" ]]; then
    old_version="$(<"${state_dir}/version")"
    [[ "${old_version}" =~ ^8\.0\.([0-9]+)$ && "${BASH_REMATCH[1]}" -ge 35 && "${BASH_REMATCH[1]}" -le 46 ]] ||
      die "MYSQL_PATCH_ROLLBACK_UNQUALIFIED: Only the separately qualified MySQL 8.0 patch upgrade path is allowed."
    "${install_dir}/bin/mysqld" --version | grep -Fq "Ver ${old_version} " || die "MYSQL_RUNTIME_STATE_MISMATCH: Installed state and actual binary disagree."
  fi
  if [[ ! -f "${state_dir}/version" && -z "${preserved}" ]]; then
    local data_parent="${data_dir}"
    while [[ ! -e "${data_parent}" ]]; do data_parent="$(dirname -- "${data_parent}")"; done
    [[ "$(stat -c '%d' -- "${data_parent}")" == "$(stat -c '%d' -- "${state_dir}")" ]] || die "MYSQL_DATA_RECOVERY_FILESYSTEM: Fresh data and recovery need the same filesystem."
  fi
  install -d -m 0700 -- "${rollback_dir}"
  mysql_task_identity >"${rollback_dir}/identity"
  : >"${rollback_dir}/transaction-started"
  mysql_capture_extra_control_paths "${preserved}"
  if [[ ! -f "${state_dir}/version" && -z "${preserved}" ]]; then mysql_snapshot_runtime_roots; fi
  : >"${rollback_dir}/control-paths"
  while IFS= read -r -d '' item; do
    [[ ! -e "${item}" && ! -L "${item}" ]] || printf '%s\0' "${item}" >>"${rollback_dir}/control-paths"
  done < <(mysql_control_paths)
  tar --acls --xattrs --selinux --numeric-owner --format=pax --pax-option=delete=atime,delete=ctime \
    --absolute-names -cpf "${rollback_dir}/controls.tar" --null -T "${rollback_dir}/control-paths"
  sha256sum "${rollback_dir}/controls.tar" | awk '{print $1}' >"${rollback_dir}/controls.sha256"
  [[ ! -e "${install_dir}" ]] || : >"${rollback_dir}/had-runtime"
  [[ ! -f "${state_dir}/version" ]] || : >"${rollback_dir}/had-managed-runtime"
  [[ ! -e "${unit_file}" ]] || : >"${rollback_dir}/had-unit"
  [[ ! -d "${data_dir}/mysql" ]] || : >"${rollback_dir}/had-database"
  mysql_systemd_property mysql.service UnitFileState >"${rollback_dir}/boot-policy"
  service_is_active && : >"${rollback_dir}/was-active" || true
  mysql_record_pending
  cp -- "${rollback_dir}/expected-controls" "${rollback_dir}/original-controls"
  cp -- "${rollback_dir}/expected-runtime" "${rollback_dir}/original-runtime"
  if service_is_active; then service_stop; fi
  : >"${rollback_dir}/cutover-started"
  if [[ -e "${install_dir}" ]]; then mv -- "${install_dir}" "${rollback_dir}/install"; fi
  mysql_record_pending
  [[ -z "${preserved}" ]] || mysql_restore_preserved_controls "${preserved}"
}

restore_rollback() {
  [[ -e "${rollback_dir}" || -L "${rollback_dir}" ]] || { echo 'MySQL rollback skipped: no pending recovery point.'; return 0; }
  mysql_assert_pending_unchanged
  [[ "$(sha256sum "${rollback_dir}/controls.tar" | awk '{print $1}')" == "$(<"${rollback_dir}/controls.sha256")" ]] ||
    die "MYSQL_RECOVERY_ARCHIVE_INVALID: Preserve the recovery point for manual review."
  local item
  if [[ -f "${rollback_dir}/cutover-started" ]]; then
    mysql_assert_no_mount_tree "${install_dir}"
    service_stop
    if [[ ! -f "${rollback_dir}/had-database" && -f "${state_dir}/initialized-v2-this-run" && -d "${data_dir}" ]]; then
      [[ "$(stat -c '%d:%i' -- "${data_dir}")" == "$(<"${rollback_dir}/new-data-root")" ]] ||
        die "MYSQL_DATA_IDENTITY_CHANGED: Preserve the database and recovery point for manual review."
      [[ "$(stat -c '%d' -- "${data_dir}")" == "$(stat -c '%d' -- "${state_dir}")" ]] ||
        die "MYSQL_DATA_RECOVERY_FILESYSTEM: Preserve the new database on its current filesystem for manual recovery."
      mysql_assert_no_mount_tree "${data_dir}"
      local original_data_identity=absent root_path root_identity root_metadata child
      if [[ -f "${rollback_dir}/runtime-root-identities" ]]; then
        while IFS= read -r -d '' root_path && IFS= read -r -d '' root_identity && IFS= read -r -d '' root_metadata; do
          [[ "${root_path}" != "${data_dir}" ]] || original_data_identity="${root_identity}"
        done <"${rollback_dir}/runtime-root-identities"
      fi
      if [[ "${original_data_identity}" == absent ]]; then
        mv -- "${data_dir}" "${rollback_dir}/failed-data"
      else
        [[ "$(stat -c '%d:%i' -- "${data_dir}")" == "${original_data_identity}" ]] || die "MYSQL_DATA_IDENTITY_CHANGED: Preserve the new database and original root identity."
        install -d -m 0700 -- "${rollback_dir}/failed-data"
        while IFS= read -r -d '' child; do mv -- "${child}" "${rollback_dir}/failed-data/"; done < <(find "${data_dir}" -mindepth 1 -maxdepth 1 -print0)
      fi
    fi
    remove_managed_clients "${rollback_dir}/clients-added"
    if [[ -e "${install_dir}" ]]; then mv -- "${install_dir}" "${rollback_dir}/failed-install"; fi
    if [[ -e "${rollback_dir}/install" ]]; then mv -- "${rollback_dir}/install" "${install_dir}"; fi
    restore_transaction_path_acl
    while IFS= read -r -d '' item; do rm -rf -- "${item}"; done < <(mysql_control_paths)
    tar --acls --xattrs --selinux --same-owner --same-permissions --numeric-owner --absolute-names \
      -xpf "${rollback_dir}/controls.tar"
    systemctl daemon-reload
    mysql_restore_runtime_root_metadata
    [[ "$(mysql_controls_digest)" == "$(<"${rollback_dir}/original-controls")" &&
       "$(mysql_digest_paths "${install_dir}")" == "$(<"${rollback_dir}/original-runtime")" ]] ||
      die "MYSQL_RECOVERY_METADATA_MISMATCH: Original controls need review; the recovery point was retained."
  fi
  if [[ -f "${rollback_dir}/was-active" ]] && ! service_is_active; then service_start; fi
  mysql_retire_point restored
}

mysql_commit_transaction() {
  [[ -d "${rollback_dir}" ]] || return 0
  mysql_assert_pending_unchanged
  mysql_retire_point verified
}
