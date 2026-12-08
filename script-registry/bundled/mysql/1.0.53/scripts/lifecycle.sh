#!/usr/bin/env bash
# Sourced after transaction.sh; preserved database state is not a fresh install.
mysql_installation_identity() {
  printf '%s\0' schema 1 component mysql install "${install_dir}" data "${data_dir}" \
    log "${log_dir}" state "${state_dir}" user "${run_user}" group "${run_group}"
}
mysql_runtime_data_identity() {
  [[ -d "${data_dir}/mysql" && ! -L "${data_dir}" && -f "${data_dir}/auto.cnf" && ! -L "${data_dir}/auto.cnf" ]] ||
    die "MYSQL_DATA_IDENTITY_UNAVAILABLE: Preserve the existing database and restore its managed identity first."
  printf '%s\0' schema 1 install "${install_dir}" data "${data_dir}" state "${state_dir}" \
    user "${run_user}" group "${run_group}" root "$(stat -c '%d:%i' -- "${data_dir}")" \
    serverIdentity "$(sha256sum "${data_dir}/auto.cnf" | awk '{print $1}')"
}
mysql_assert_effective_paths() {
  local option options basedir="" datadir="" error_file=""
  [[ -x "${install_dir}/bin/my_print_defaults" ]] || die "MYSQL_CONFIG_READER_UNAVAILABLE: The native option reader is missing."
  options="$("${install_dir}/bin/my_print_defaults" --defaults-file="${config_file}" mysqld)" || die "MYSQL_CONFIG_READ_FAILED: Cannot read the native managed options."
  while IFS= read -r option; do
    case "${option}" in
      --basedir=*) basedir="${option#*=}" ;;
      --datadir=*) datadir="${option#*=}" ;;
      --log-error=*|--log_error=*) error_file="${option#*=}" ;;
    esac
  done <<<"${options}"
  [[ "${basedir}" == "${install_dir}" && "${datadir}" == "${data_dir}" &&
     "${error_file}" == /* && "$(dirname -- "${error_file}")" == "${log_dir}" ]] ||
    die "MYSQL_RUNTIME_LAYOUT_CHANGED: Native server paths differ from the managed installation."
  [[ -d "${log_dir}" && ! -L "${log_dir}" ]] || die "MYSQL_LOG_IDENTITY_UNAVAILABLE: Preserve the selected log directory."
}
mysql_record_runtime_identity() {
  local identity="${state_dir}/runtime-data-identity" temporary
  if [[ -e "${identity}" ]]; then
    mysql_guard_control_path "${identity}"
    cmp -s -- "${identity}" <(mysql_runtime_data_identity) || die "MYSQL_DATA_IDENTITY_CHANGED: Preserve the replaced database and its original managed state."
    return 0
  fi
  temporary="$(mktemp "${state_dir}/.runtime-data-identity.XXXXXX")"
  mysql_runtime_data_identity >"${temporary}"
  chmod 0600 -- "${temporary}"
  mv -- "${temporary}" "${identity}"
}
mysql_preserved_directory() {
  local pointer="${state_dir}/preserved-installation" directory
  [[ -e "${pointer}" || -L "${pointer}" ]] || return 1
  mysql_guard_control_path "${pointer}"
  [[ -f "${pointer}" && ! -L "${pointer}" ]] || die "MYSQL_PRESERVED_STATE_INVALID: Preserve the retained installation state."
  directory="$(<"${pointer}")"
  [[ "${directory}" == "${state_dir}/recovery-history/"*/recovery ]] || die "MYSQL_PRESERVED_STATE_INVALID: The retained installation reference is invalid."
  mysql_guard_control_path "${directory}"
  [[ -d "${directory}" && -f "${directory}/preserved-identity" && "$(<"${directory}/outcome")" == preserved-uninstall ]] ||
    die "MYSQL_PRESERVED_STATE_INVALID: The retained installation point is unavailable."
  [[ -f "${directory}/preserved-format" && "$(<"${directory}/preserved-format")" == 1 ]] || die "MYSQL_PRESERVED_FORMAT_UNQUALIFIED: Preserve the retained state and use its qualified recovery workflow."
  cmp -s -- "${directory}/preserved-identity" <(mysql_installation_identity) || die "MYSQL_PRESERVED_IDENTITY_MISMATCH: Reinstall using the preserved database paths and runtime account."
  cmp -s -- "${directory}/preserved-data-identity" <(mysql_runtime_data_identity) || die "MYSQL_PRESERVED_DATA_CHANGED: Preserve the replaced database and retained state for review."
  [[ "$(sha256sum "${directory}/controls.tar" | awk '{print $1}')" == "$(<"${directory}/controls.sha256")" ]] || die "MYSQL_PRESERVED_CONTROLS_INVALID: The retained control archive failed verification."
  mysql_preserved_import_files "${directory}" >/dev/null
  printf '%s' "${directory}"
}
mysql_preserved_import_files() {
  local directory="$1" imports="${1}/preserved-mysql-files"
  if [[ -e "${imports}" || -L "${imports}" ]]; then
    [[ -f "${directory}/preserved-mysql-files.sha256" &&
       "$(mysql_digest_paths "${imports}")" == "$(<"${directory}/preserved-mysql-files.sha256")" ]] ||
      die "MYSQL_PRESERVED_IMPORTS_CHANGED: Preserve the retained import files and their recovery point."
    printf '%s' "${imports}"
  fi
}
mysql_stage_preserved_imports() {
  local stage="$1" directory imports
  directory="$(mysql_preserved_directory)"
  imports="$(mysql_preserved_import_files "${directory}")"
  [[ -n "${imports}" ]] || return 0
  if [[ -e "${stage}/mysql-files" || -L "${stage}/mysql-files" ]]; then rmdir -- "${stage}/mysql-files" || die "MYSQL_IMPORT_STAGE_OCCUPIED: Preserve the staged runtime for review."; fi
  cp -a -- "${imports}" "${stage}/mysql-files"
}

mysql_assert_preserved_available() {
  local directory="$1" path
  [[ ! -e "${install_dir}" && ! -L "${install_dir}" && ! -e "${config_file}" && ! -L "${config_file}" &&
     ! -e "${unit_file}" && ! -L "${unit_file}" && ! -e "${unit_file}.d" && ! -L "${unit_file}.d" ]] ||
    die "MYSQL_PRESERVED_TARGET_OCCUPIED: Preserve the resources created after uninstall."
  [[ -z "$(mysql_systemd_property mysql.service FragmentPath)" ]] ||
    die "MYSQL_SERVICE_UNOWNED: Another service occupies the preserved installation."
  while IFS= read -r -d '' path; do
    [[ ! -e "${path}" && ! -L "${path}" ]] || die "MYSQL_PRESERVED_TARGET_OCCUPIED: A retained client or boot link was replaced externally."
  done <"${directory}/extra-control-paths"
}
mysql_capture_extra_control_paths() {
  local directory="$1" path target candidate
  : >"${rollback_dir}/extra-control-paths"
  if [[ -n "${directory}" ]]; then
    cp -- "${directory}/extra-control-paths" "${rollback_dir}/extra-control-paths"
    return 0
  fi
  for path in /usr/local/bin/mysql /usr/local/bin/mysqldump /usr/local/bin/mysqladmin; do
    if [[ -L "${path}" && "$(readlink -- "${path}")" == "${install_dir}/bin/$(basename -- "${path}")" ]]; then
      printf '%s\0' "${path}" >>"${rollback_dir}/extra-control-paths"
    fi
  done
  path=/etc/systemd/system/multi-user.target.wants/mysql.service
  if [[ ! -e "${path}" && ! -L "${path}" ]]; then printf '%s\0' "${path}" >>"${rollback_dir}/extra-control-paths"; fi
  # Only links that resolve to this exact managed unit belong to this point.
  for candidate in /etc/systemd/system /run/systemd/system; do
    [[ -d "${candidate}" ]] || continue
    while IFS= read -r -d '' path; do
      target="$(readlink -f -- "${path}" || true)"
      if [[ "${target}" == "${unit_file}" ]]; then
        mysql_guard_control_path "$(dirname -- "${path}")"
        printf '%s\0' "${path}" >>"${rollback_dir}/extra-control-paths"
      fi
    done < <(find "${candidate}" -type l -print0)
  done
}
mysql_restore_preserved_controls() {
  local directory="$1"
  : >"${rollback_dir}/had-preserved-installation"
  [[ ! -f "${directory}/was-active" ]] || : >"${rollback_dir}/preserved-was-active"
  tar --acls --xattrs --selinux --same-owner --same-permissions --numeric-owner --absolute-names -xpf "${directory}/controls.tar"
  timeout 15 systemctl daemon-reload || die "MYSQL_SERVICE_STATE_UNAVAILABLE: Cannot reload restored service controls."
  mysql_record_pending
}
mysql_reinstall_preserves_stopped() {
  if [[ -f "${rollback_dir}/had-preserved-installation" ]]; then
    [[ ! -f "${rollback_dir}/preserved-was-active" ]]
  else [[ -f "${rollback_dir}/had-managed-runtime" && ! -f "${rollback_dir}/was-active" ]]; fi
}
mysql_complete_preserved_uninstall() {
  local parent="${state_dir}/recovery-history" retired pointer archive_parent="${state_dir}/removed" archive attempt archive_created=false
  mysql_assert_pending_unchanged
  [[ -d "${parent}" ]] || install -d -m 0700 -- "${parent}"
  retired="$(mktemp -d "${parent}/${ONEINSTACK_TASK_ID}.XXXXXX")"
  printf '%s\n' 1 >"${rollback_dir}/preserved-format"
  mysql_installation_identity >"${rollback_dir}/preserved-identity"
  mysql_runtime_data_identity >"${rollback_dir}/preserved-data-identity"
  printf '%s\n' preserved-uninstall >"${rollback_dir}/outcome"
  pointer="$(mktemp "${state_dir}/.preserved-installation.XXXXXX")"
  printf '%s\n' "${retired}/recovery" >"${pointer}"
  chmod 0600 -- "${pointer}"
  mv -- "${pointer}" "${state_dir}/preserved-installation"
  mysql_record_pending
  mv -- "${rollback_dir}" "${retired}/recovery"
  printf '%s\n' "${retired}/recovery/install" >"${retired}/recovery/program-archive"
  # Import/export files are user data even though their path is under the prefix.
  if [[ -e "${retired}/recovery/install/mysql-files" || -L "${retired}/recovery/install/mysql-files" ]]; then
    if ! mv -- "${retired}/recovery/install/mysql-files" "${retired}/recovery/preserved-mysql-files"; then
      printf 'WARNING: MySQL program and import files remain in private recovery history.\n' >&2
      return 0
    fi
    mysql_digest_paths "${retired}/recovery/preserved-mysql-files" >"${retired}/recovery/preserved-mysql-files.sha256"
  fi
  # GC may remove a program archive; retained control/data ownership stays separate.
  mysql_guard_control_path "${archive_parent}"
  [[ -d "${archive_parent}" ]] || install -d -m 0700 -- "${archive_parent}"
  # Panel's existing archive inventory accepts canonical UTC timestamps only.
  for attempt in 1 2 3 4 5; do
    archive="${archive_parent}/$(date -u +%Y%m%dT%H%M%SZ)"
    if mkdir -m 0700 -- "${archive}" 2>/dev/null; then archive_created=true; break; fi
    [[ -e "${archive}" || -L "${archive}" ]] || break
    [[ "${attempt}" == 5 ]] || sleep 1
  done
  if [[ "${archive_created}" != true ]]; then
    printf 'WARNING: MySQL program archive remains protected in its private recovery history.\n' >&2
    return 0
  fi
  if ! mv -- "${retired}/recovery/install" "${archive}/install"; then
    printf 'WARNING: MySQL program archive remains in its private recovery history.\n' >&2
    return 0
  fi
  printf '%s\n' "${archive}/install" >"${retired}/recovery/program-archive"
  printf '%s\0' schema 1 component mysql packageVersion "${package_version:-1.0.53}" \
    installPath "${install_dir}" dataPath "${data_dir}" logPath "${log_dir}" taskId "${ONEINSTACK_TASK_ID}" \
    contentType program-config retentionDays "${archive_retention_days}" retentionConfirmed "${archive_retention_confirmed}" \
    createdAt "$(date -u +%Y-%m-%dT%H:%M:%SZ)" >"${archive}/.oneinstack-artifact.meta"
  chmod 0640 -- "${archive}/.oneinstack-artifact.meta"
}
