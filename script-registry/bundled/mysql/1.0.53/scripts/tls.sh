#!/usr/bin/env bash
# Maintained private libraries are part of the signed component, never system SSL.
mysql_tls_files="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../files" && pwd)"
mysql_tls_overlay=""; mysql_tls_crypto_sha=""; mysql_tls_ssl_sha=""; mysql_tls_overlay_sha=""; mysql_tls_config_dir=""
mysql_tls_require_profile() {
  local id version architecture filename digest crypto ssl config policy vendor extra
  mysql_tls_overlay=""
  [[ -n "${system_id}" && -n "${system_version}" ]] || check_host
  while IFS=$'\t' read -r id version architecture filename digest crypto ssl config policy vendor extra; do
    [[ "${id}" != \#* && -n "${id}" ]] || continue
    [[ "${id}" == "${system_id}" && "${version}" == "${system_version}" && "${architecture}" == "$(architecture_name)" ]] || continue
    [[ -z "${extra}" && "${filename}" =~ ^mysql-openssl-3\.5\.10-[a-z0-9.-]+\.tar\.gz$ &&
       "${digest}" =~ ^[a-f0-9]{64}$ && "${crypto}" =~ ^[a-f0-9]{64}$ && "${ssl}" =~ ^[a-f0-9]{64}$ &&
       "${config}" == /usr/local/mysql/ssl && "${policy}" == builtin-default-base-legacy-no-external-modules &&
       "${vendor}" == "${source_sha256}" ]] || die "MYSQL_TLS_PROFILE_INVALID: The maintained TLS profile is not valid for this vendor runtime."
    mysql_tls_overlay="${mysql_tls_files}/tls/${filename}"
    [[ -f "${mysql_tls_overlay}" && ! -L "${mysql_tls_overlay}" ]] || die "MYSQL_TLS_ARTIFACT_MISSING: Use a component package with the matching maintained TLS artifact."
    printf '%s  %s\n' "${digest}" "${mysql_tls_overlay}" | sha256sum --check --status 2>/dev/null || die "MYSQL_TLS_ARTIFACT_INVALID: The maintained TLS artifact failed verification."
    mysql_tls_overlay_sha="${digest}"; mysql_tls_crypto_sha="${crypto}"; mysql_tls_ssl_sha="${ssl}"; mysql_tls_config_dir="${config}"
    break
  done <"${mysql_tls_files}/tls-profiles.tsv"
  [[ -n "${mysql_tls_overlay}" ]] || die "MYSQL_TLS_PROFILE_UNQUALIFIED: No maintained private TLS artifact is qualified for this exact OS release and architecture."
}
mysql_tls_assert_option_policy() {
  local runtime="$1" defaults_file="$2" options option name value mode=OFF
  [[ -f "${defaults_file}" && ! -L "${defaults_file}" && -x "${runtime}/bin/my_print_defaults" ]] ||
    die "MYSQL_TLS_CONFIG_READER_UNAVAILABLE: Preserve the configuration and restore its native option reader."
  # The genuine server reads these four groups, including nested include files.
  # Retain reader diagnostics in memory: a missing include can exit successfully.
  options="$(timeout 15 "${runtime}/bin/my_print_defaults" --defaults-file="${defaults_file}" mysql_cluster mysqld server mysqld-8.0 2>&1)" ||
    die "MYSQL_TLS_CONFIG_UNREADABLE: Cannot inspect all effective server options; no policy was changed."
  while IFS= read -r option; do
    [[ -n "${option}" ]] || continue
    [[ "${option}" == --* ]] || die "MYSQL_TLS_CONFIG_UNREADABLE: Resolve native option-reader diagnostics before upgrading."
    name="${option%%=*}"; name="${name//_/-}"; name="${name,,}"
    name="${name/--loose-/--}"
    value="${option#*=}"
    case "${name}" in
      --ssl-fips-mode)
        [[ "${option}" == *=* ]] || die "MYSQL_TLS_POLICY_UNQUALIFIED: An explicit FIPS option requires a separately qualified runtime."
        mode="${value^^}"
        ;;
      --skip-ssl-fips-mode|--disable-ssl-fips-mode)
        [[ "${option}" != *=* ]] || die "MYSQL_TLS_POLICY_UNQUALIFIED: Preserve the explicit FIPS option modifier for review."
        mode=OFF
        ;;
    esac
  done <<<"${options}"
  case "${mode}" in OFF|0) ;; *) die "MYSQL_TLS_POLICY_UNQUALIFIED: Configured FIPS mode requires a separately qualified runtime; no settings were overwritten." ;; esac
}
mysql_tls_preflight_configuration() (
  local runtime="$1" staged="${2:-false}" retained directory defaults_file="${config_file}"
  if [[ ! -e "${defaults_file}" && ! -L "${defaults_file}" ]]; then
    [[ -e "${state_dir}/preserved-installation" || -L "${state_dir}/preserved-installation" ]] || return 0
    # After program-cache GC the preserved native reader may be gone. Inspect
    # the authenticated controls with the new staged reader before any stop.
    [[ "${staged}" == true ]] || return 0
    retained="$(mysql_preserved_directory)"
    directory="$(mktemp -d "${work_dir}/tls-config.XXXXXX")"
    trap 'rm -rf --one-file-system -- "${directory}"' EXIT
    defaults_file="${directory}/my.cnf"
    tar --absolute-names --extract --to-stdout --file="${retained}/controls.tar" -- "${config_file}" >"${defaults_file}" 2>/dev/null ||
      die "MYSQL_TLS_CONFIG_UNREADABLE: The retained server configuration is unavailable; preserved data was not changed."
    chmod 0600 -- "${defaults_file}"
  fi
  mysql_tls_assert_option_policy "${runtime}" "${defaults_file}"
  if [[ "${staged}" == true ]]; then
    # Validate the actual candidate libraries and persisted server options too.
    # This does not initialize or start the server and never rewrites policy.
    timeout 30 "${runtime}/bin/mysqld" --defaults-file="${defaults_file}" --validate-config \
      --basedir="${runtime}" --user="${run_user}" >/dev/null 2>&1 ||
      die "MYSQL_TLS_CONFIG_UNQUALIFIED: The staged maintained runtime cannot validate the retained server policy."
  fi
)
mysql_tls_preflight_policy() {
  local unit_environment unit_files unit_command policy_command pid entry option running_defaults_seen=false
  [[ ! -r /proc/sys/crypto/fips_enabled || "$(</proc/sys/crypto/fips_enabled)" == 0 ]] || die "MYSQL_TLS_POLICY_UNQUALIFIED: FIPS requires a separately qualified runtime; existing files were preserved."
  [[ -z "${OPENSSL_CONF:-}${OPENSSL_MODULES:-}${OPENSSL_ENGINES:-}${LD_PRELOAD:-}${LD_LIBRARY_PATH:-}" ]] || die "MYSQL_TLS_POLICY_UNQUALIFIED: External crypto or loader settings require separate qualification."
  [[ -z "${MYSQL_GROUP_SUFFIX:-}${MYSQL_HOME:-}" ]] || die "MYSQL_OPTION_FILES_UNQUALIFIED: External MySQL option-file environment requires separate qualification; no settings were changed."
  [[ ! -e "${mysql_tls_config_dir}/openssl.cnf" ]] || die "MYSQL_TLS_POLICY_UNQUALIFIED: Preserve the external OpenSSL policy and qualify it before upgrading."
  if has_systemd; then
    unit_environment="$(mysql_systemd_property mysql.service Environment)" || die "MYSQL_TLS_SERVICE_STATE_UNAVAILABLE: Cannot inspect the service environment."
    unit_files="$(mysql_systemd_property mysql.service EnvironmentFiles)" || die "MYSQL_TLS_SERVICE_STATE_UNAVAILABLE: Cannot inspect environment-file policy."
    unit_command="$(mysql_systemd_property mysql.service ExecStart)" || die "MYSQL_TLS_SERVICE_STATE_UNAVAILABLE: Cannot inspect service command policy."
    [[ -z "${unit_files}" ]] || die "MYSQL_TLS_POLICY_UNQUALIFIED: Service environment files require separate qualification; no settings were overwritten."
    ! grep -Eq '(^|[[:space:]"])(OPENSSL_CONF|OPENSSL_MODULES|OPENSSL_ENGINES|LD_PRELOAD|LD_LIBRARY_PATH)=' <<<"${unit_environment}" || die "MYSQL_TLS_POLICY_UNQUALIFIED: Preserve the service crypto/loader overrides for review."
    ! grep -Eq '(^|[[:space:]"])(MYSQL_GROUP_SUFFIX|MYSQL_HOME)=' <<<"${unit_environment}" || die "MYSQL_OPTION_FILES_UNQUALIFIED: Preserve the service option-file environment for separate qualification."
    if [[ -n "${unit_command}" ]]; then
      # The qualified reader inspects /etc/my.cnf and its native includes.
      # Other option-file selectors can conceal FIPS policy in another file
      # or group. Refuse before stopping the service or opening a transaction.
      policy_command="$(sed -E 's/(^|[[:space:]"])--defaults[-_]file=\/etc\/my\.cnf([[:space:];"]|$)/\1\2/g' <<<"${unit_command}")"
      [[ "${policy_command}" != "${unit_command}" ]] &&
        ! grep -Eq -- '(^|[[:space:]"])--(defaults[-_](file|extra[-_]file|group[-_]suffix)|no[-_]defaults)([=[:space:];"]|$)' <<<"${policy_command}" ||
        die "MYSQL_OPTION_FILES_UNQUALIFIED: This profile requires --defaults-file=/etc/my.cnf with native include files; alternate files, extra files, group suffixes and --no-defaults require separate qualification. Existing controls and data were preserved."
    fi
    ! grep -Eqi -- '(^|[[:space:]"])--(loose[-_]|skip[-_]|disable[-_])?ssl[-_]fips[-_]mode([=[:space:];"]|$)' <<<"${unit_command}" || die "MYSQL_TLS_POLICY_UNQUALIFIED: Service command-line FIPS overrides require separate qualification; no service controls were changed."
    pid="$(mysql_systemd_property mysql.service MainPID)"
    if [[ "${pid}" =~ ^[1-9][0-9]*$ ]]; then
      [[ -r "/proc/${pid}/cmdline" ]] || die "MYSQL_TLS_SERVICE_STATE_UNAVAILABLE: Cannot inspect the running service command."
      # daemon-reload can change ExecStart while the old process keeps its
      # selectors. Inspect that process too, before replacing its libraries.
      while IFS= read -r -d '' entry; do
        option="${entry%%=*}"; option="${option//_/-}"; option="${option,,}"
        case "${option}" in
          --defaults-file)
            [[ "${entry}" == *=* && "${entry#*=}" == "${config_file}" ]] || die "MYSQL_OPTION_FILES_UNQUALIFIED: Preserve the running service's alternate option-file selection for separate qualification."
            running_defaults_seen=true
            ;;
          --defaults-extra-file|--defaults-group-suffix|--no-defaults)
            die "MYSQL_OPTION_FILES_UNQUALIFIED: Preserve the running service's option-file overrides for separate qualification."
            ;;
          --ssl-fips-mode|--loose-ssl-fips-mode|--skip-ssl-fips-mode|--disable-ssl-fips-mode)
            die "MYSQL_TLS_POLICY_UNQUALIFIED: Preserve the running service's command-line FIPS policy for separate qualification."
            ;;
        esac
      done <"/proc/${pid}/cmdline"
      [[ "${running_defaults_seen}" == true ]] || die "MYSQL_OPTION_FILES_UNQUALIFIED: The running service does not use the qualified /etc/my.cnf option-file profile."
      [[ -r "/proc/${pid}/environ" ]] || die "MYSQL_TLS_SERVICE_STATE_UNAVAILABLE: Cannot inspect the running service environment."
      while IFS= read -r -d '' entry; do
        case "${entry}" in OPENSSL_CONF=*|OPENSSL_MODULES=*|OPENSSL_ENGINES=*|LD_PRELOAD=*|LD_LIBRARY_PATH=*) die "MYSQL_TLS_POLICY_UNQUALIFIED: Preserve the running service crypto/loader overrides." ;; esac
        case "${entry}" in MYSQL_GROUP_SUFFIX=*|MYSQL_HOME=*) die "MYSQL_OPTION_FILES_UNQUALIFIED: Preserve the running service option-file environment for separate qualification." ;; esac
      done <"/proc/${pid}/environ"
    fi
  fi
  mysql_tls_preflight_configuration "${install_dir}"
}
mysql_tls_assert_files() {
  local runtime="$1" name expected result
  for name in libcrypto.so.3 libssl.so.3; do
    expected="${mysql_tls_crypto_sha}"; [[ "${name}" != libssl.so.3 ]] || expected="${mysql_tls_ssl_sha}"
    [[ -f "${runtime}/lib/private/${name}" && ! -L "${runtime}/lib/private/${name}" ]] || die "MYSQL_TLS_RUNTIME_INVALID: Private TLS libraries must be regular verified files."
    printf '%s  %s\n' "${expected}" "${runtime}/lib/private/${name}" | sha256sum --check --status 2>/dev/null || die "MYSQL_TLS_RUNTIME_INVALID: The installed private TLS library failed verification."
  done
  for name in mysqld mysql mysqladmin mysqldump; do
    result="$(ldd "${runtime}/bin/${name}" 2>&1)" || die "MYSQL_TLS_LINKAGE_UNAVAILABLE: Cannot inspect native runtime linkage."
    grep -Fq "libssl.so.3 => ${runtime}/bin/../lib/private/libssl.so.3 " <<<"${result}" ||
      grep -Fq "libssl.so.3 => ${runtime}/lib/private/libssl.so.3 " <<<"${result}" || die "MYSQL_TLS_LINKAGE_INVALID: The server/client must load its own maintained TLS library."
    grep -Fq "libcrypto.so.3 => ${runtime}/bin/../lib/private/libcrypto.so.3 " <<<"${result}" ||
      grep -Fq "libcrypto.so.3 => ${runtime}/lib/private/libcrypto.so.3 " <<<"${result}" || die "MYSQL_TLS_LINKAGE_INVALID: The server/client must load its own maintained crypto library."
  done
}
mysql_stage_maintained_tls() {
  local runtime="$1" directory names name
  names="$(tar -tzf "${mysql_tls_overlay}")" || die "MYSQL_TLS_ARTIFACT_INVALID: Cannot inspect the maintained TLS archive."
  [[ "${names}" == $'libcrypto.so.3\nlibssl.so.3\noverlay.json' ]] || die "MYSQL_TLS_ARTIFACT_INVALID: Unexpected TLS archive members."
  while IFS= read -r name; do [[ "${name:0:1}" == - ]] || die "MYSQL_TLS_ARTIFACT_INVALID: TLS archive members must be regular files."; done < <(tar -tvzf "${mysql_tls_overlay}")
  directory="$(mktemp -d "${work_dir}/tls.XXXXXX")"
  tar -xzf "${mysql_tls_overlay}" --no-same-owner --no-same-permissions -C "${directory}"
  for name in libcrypto.so.3 libssl.so.3; do
    [[ -f "${runtime}/lib/private/${name}" && ! -L "${runtime}/lib/private/${name}" ]] || die "MYSQL_TLS_VENDOR_LAYOUT_UNQUALIFIED: Preserve the unexpected vendor library layout."
    install -m 0755 -- "${directory}/${name}" "${runtime}/lib/private/${name}"
  done
  mysql_tls_assert_files "${runtime}"
  printf 'openssl=3.5.10\noverlaySHA256=%s\n' "${mysql_tls_overlay_sha}" >"${runtime}/.oneinstack-private-tls"
}
mysql_tls_assert_loaded() {
  local pid name inode mapped_path
  pid="$(mysql_systemd_property mysql.service MainPID)"
  [[ "${pid}" =~ ^[1-9][0-9]*$ && -r "/proc/${pid}/maps" ]] || die "MYSQL_TLS_PROCESS_UNAVAILABLE: Cannot verify the running TLS library identity."
  for name in libcrypto.so.3 libssl.so.3; do
    inode="$(stat -c '%i' -- "${install_dir}/lib/private/${name}")"
    mapped_path="${install_dir}/lib/private/${name}"; mapped_path="${mapped_path// /\\040}"
    ONEINSTACK_MYSQL_TLS_MAP_PATH="${mapped_path}" awk -v inode="${inode}" '$5 == inode && index($0, ENVIRON["ONEINSTACK_MYSQL_TLS_MAP_PATH"]) && $0 !~ / \(deleted\)$/ {found=1} END {exit !found}' "/proc/${pid}/maps" || die "MYSQL_TLS_PROCESS_MISMATCH: Restart with the verified maintained runtime before accepting this installation."
  done
}
