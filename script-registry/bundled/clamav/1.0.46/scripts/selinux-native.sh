#!/usr/bin/env bash
# Only the native Rocky9 policy has been inspected. Do not apply these types to
# other distributions or relabel existing external data to guess compatibility.
# shellcheck disable=SC2034,SC2154
selinux_native_records="${state_dir}/selinux-native-paths"

selinux_native_profile() {
  [[ "${system_id}" == rocky && "${system_version%%.*}" == 9 && "${host_arch}" == amd64 ]]
}

selinux_native_pattern() {
  local path="$1"
  [[ "${path}" != "${runtime_dir}" ]] || path=/var/run/oneinstack-clamav
  printf '%s(/.*)?' "${path//./\\.}"
}

selinux_native_local_context() {
  local pattern="$1"
  LC_ALL=C semanage fcontext -l -C | awk -v p="${pattern//\\/\\\\}" '$1==p {print $NF}'
}

selinux_native_check_existing() (
  local path="$1" expected="$2" entry context entries
  [[ -e "${path}" ]] || return 0
  [[ -d "${path}" && ! -L "${path}" ]] || die 'SELINUX_PATH_UNQUALIFIED: managed SELinux roots must be real directories.'
  entries="$(mktemp)"
  trap 'rm -f -- "${entries}"' EXIT
  find "${path}" -print0 >"${entries}" || die 'SELINUX_PATH_UNQUALIFIED: cannot enumerate an existing managed path.'
  while IFS= read -r -d '' entry; do
    [[ ! -L "${entry}" && ( -d "${entry}" || -f "${entry}" || ( -S "${entry}" && "${entry}" == "${socket_path}" ) ) ]] || die 'SELINUX_PATH_UNQUALIFIED: existing database/log/runtime special files require an explicit migration.'
    context="$(stat -c '%C' "${entry}")" || die 'SELINUX_CONTEXT_UNAVAILABLE: cannot read an existing path context.'
    [[ "${context}" == *":${expected}:s0" ]] || die 'SELINUX_EXISTING_PATH_UNQUALIFIED: existing content has a different type/range; preserve it and qualify its native policy before migration.'
  done <"${entries}"
)

selinux_native_precheck() {
  selinux_native_profile || die 'SELINUX_POLICY_REQUIRED: no qualified native SELinux path profile exists for this system.'
  command -v semanage >/dev/null 2>&1 && command -v matchpathcon >/dev/null 2>&1 && command -v restorecon >/dev/null 2>&1 || die 'SELINUX_TOOLS_REQUIRED: install the native policycoreutils and policycoreutils-python-utils prerequisites.'
  local reference type context path
  while read -r reference type; do
    context="$(matchpathcon -n "${reference}")" || die 'SELINUX_POLICY_REQUIRED: native ClamAV reference context is unavailable.'
    [[ "${context}" == "system_u:object_r:${type}:s0" ]] || die 'SELINUX_POLICY_REQUIRED: native ClamAV reference types differ; do not overwrite an unknown host policy.'
  done <<'CLAMAV_NATIVE_CONTEXTS'
/var/lib/clamav antivirus_db_t
/var/log/clamav antivirus_log_t
/var/run/clamd.scan antivirus_var_run_t
/usr/sbin/clamd antivirus_exec_t
/usr/bin/freshclam antivirus_exec_t
CLAMAV_NATIVE_CONTEXTS
  for path in "${data_dir}" "${log_dir}" "${runtime_dir}"; do
    [[ "${path}" =~ ^/[A-Za-z0-9_./-]+$ ]] || die 'SELINUX_PATH_UNQUALIFIED: native SELinux paths need plain normalized absolute names.'
  done
  selinux_native_check_existing "${data_dir}" antivirus_db_t
  if is_managed; then
    selinux_native_check_existing "${log_dir}" antivirus_log_t
    selinux_native_check_existing "${runtime_dir}" antivirus_var_run_t
  else
    [[ ! -e "${config_dir}" && ! -L "${config_dir}" && ! -e "${log_dir}" && ! -L "${log_dir}" && ! -e "${runtime_dir}" && ! -L "${runtime_dir}" ]] || die 'SELINUX_MANAGED_PATH_CONFLICT: preserve existing Oneinstack paths and recover their original task before a fresh installation.'
  fi
}

selinux_native_add_path() {
  local path="$1" type="$2" marker="$3" pattern context actual
  pattern="$(selinux_native_pattern "${path}")"
  context="$(selinux_native_local_context "${pattern}")"
  if [[ -n "${context}" ]]; then
    [[ "${context}" == "system_u:object_r:${type}:s0" ]] || die 'SELINUX_LOCAL_POLICY_CONFLICT: preserve an administrator context mapping that differs from the native ClamAV type.'
  else
    context="$(matchpathcon -n "${path}")"
    if [[ "${context}" != "system_u:object_r:${type}:s0" ]]; then
      semanage fcontext -a -t "${type}" "${pattern}" || die 'SELINUX_LOCAL_POLICY_FAILED: native scoped path registration failed.'
      context="$(selinux_native_local_context "${pattern}")"
      [[ "${context}" == "system_u:object_r:${type}:s0" ]] || die 'SELINUX_LOCAL_POLICY_FAILED: scoped path registration has an unexpected identity.'
      printf '%s|%s\n' "${pattern}" "${context}" >>"${selinux_native_records}"
      printf '%s|%s\n' "${pattern}" "${context}" >>"${security_point}/selinux-new-rules"
    fi
  fi
  # Only paths absent at the original recovery point may be relabeled. Existing
  # external data must already have its native type; never rewrite its labels.
  if [[ -f "${security_point}/${marker}" && -e "${path}" ]]; then
    restorecon -RF -- "${path}" || die 'SELINUX_CONTEXT_RESTORE_FAILED: could not label a newly created managed path.'
  fi
  selinux_native_check_existing "${path}" "${type}"
}

selinux_native_configure() {
  selinux_is_enforcing || return 0
  selinux_native_profile || die 'SELINUX_POLICY_REQUIRED: no qualified native SELinux path profile exists for this system.'
  if [[ -e "${security_pending}" ]]; then
    security_owner
    selinux_native_add_path "${data_dir}" antivirus_db_t new-data-dir
    selinux_native_add_path "${log_dir}" antivirus_log_t new-log-dir
    selinux_native_add_path "${runtime_dir}" antivirus_var_run_t new-runtime-dir
  else
    # Ordinary configuration tasks have their own config recovery boundary.
    # Validate the installed registrations without claiming the old install
    # point, adding new rules or relabeling existing administrator content.
    local path type context
    while IFS='|' read -r path type; do
      context="$(matchpathcon -n "${path}")" || die 'SELINUX_CONTEXT_UNAVAILABLE: native managed path lookup failed.'
      [[ "${context}" == "system_u:object_r:${type}:s0" ]] || die 'SELINUX_LOCAL_POLICY_CHANGED: recover the installed native path policy before changing configuration.'
      selinux_native_check_existing "${path}" "${type}"
    done <<CLAMAV_MANAGED_CONTEXTS
${data_dir}|antivirus_db_t
${log_dir}|antivirus_log_t
${runtime_dir}|antivirus_var_run_t
CLAMAV_MANAGED_CONTEXTS
  fi
}

selinux_native_remove_rules() {
  local records="$1" pattern expected current
  [[ -f "${records}" ]] || return 0
  selinux_native_profile || die 'SELINUX_POLICY_REQUIRED: cannot remove native scoped records using a different host profile.'
  while IFS='|' read -r pattern expected; do
    [[ "${pattern}" == "$(selinux_native_pattern "${data_dir}")" || "${pattern}" == "$(selinux_native_pattern "${log_dir}")" || "${pattern}" == "$(selinux_native_pattern "${runtime_dir}")" ]] || die 'SELINUX_RECORD_UNQUALIFIED: scoped policy record is outside the managed paths.'
    current="$(selinux_native_local_context "${pattern}")"
    [[ -n "${current}" ]] || continue
    if [[ "${current}" != "${expected}" ]]; then
      printf 'WARNING: SELINUX_LOCAL_POLICY_CHANGED: preserving an administrator-modified scoped rule.\n' >&2
      continue
    fi
    semanage fcontext -d "${pattern}" || return 1
  done <"${records}"
  # Preserve current labels on retained database content. It was either already
  # native-labeled before installation, or created by this task; do not relabel
  # later user files while removing the component's exact local registrations.
}
