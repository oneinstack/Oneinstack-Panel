#!/usr/bin/env bash
set -Eeuo pipefail
umask 027

component_id="mysql"
software_version="${SOFTWARE_VERSION:-8.0.46}"
patch_version=""
install_dir="${INSTALL_DIR:-/usr/local/mysql}"
data_dir="${DATA_DIR:-/data/mysql}"
log_dir="${LOG_DIR:-/data/mysql}"
mysql_port="${MYSQL_PORT:-3306}"
bind_address="${MYSQL_BIND_ADDRESS:-127.0.0.1}"
mysql_password="${MYSQL_PASSWORD:-}"
mysql_username="${MYSQL_USERNAME:-root}"
run_user="${RUN_USER:-mysql}"
run_group="${RUN_GROUP:-mysql}"
migrate_external="${MIGRATE_EXTERNAL_MYSQL:-false}"
migrate_external_confirm="${MIGRATE_EXTERNAL_CONFIRM:-false}"
reset_existing_root_password="${RESET_EXISTING_ROOT_PASSWORD:-false}"
reset_existing_root_password_confirm="${RESET_EXISTING_ROOT_PASSWORD_CONFIRM:-false}"
state_root="${COMPONENT_STATE_DIR:-${ONEINSTACK_COMPONENT_STATE:-/var/lib/oneinstack/components}}"
state_dir="${state_root}/${component_id}"
rollback_dir="${state_dir}/security-rollback"
unit_file="/etc/systemd/system/mysql.service"
config_file="/etc/my.cnf"
external_migration_dir="${rollback_dir}/external"
install_parameters_file="${state_dir}/install-parameters"
managed_path_acl_file="${state_dir}/managed-path-acl"
transaction_path_acl_file="${rollback_dir}/path-acl-added"
source_url=""
source_signature_url=""
source_sha256=""
source_fingerprint=""
source_archive=""
host_arch=""
system_id=""
system_version=""
package_manager=""
install_mode="${ONEINSTACK_INSTALL_MODE:-center}"
offline_package_path="${ONEINSTACK_OFFLINE_PACKAGE_PATH:-}"
release_key_file="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/../files" && pwd)/mysql-release-2025.asc"

die() { echo "ERROR: $*" >&2; exit 1; }
artifact_cache_lock_fd=""
acquire_artifact_cache_lock() {
  [[ -n "${artifact_cache_lock_fd}" ]] && return 0
  require_command flock
  exec {artifact_cache_lock_fd}>/run/lock/oneinstack-artifacts.lock
  flock -x "${artifact_cache_lock_fd}" || die "Cannot lock Panel download cache."
}
mark_artifact_cache_verified() {
  local cache_file="$1" expected="$2" marker
  [[ "${expected}" =~ ^[0-9a-f]{64}$ ]] || return 1
  marker="$(mktemp "${cache_file}.verified.tmp.XXXXXX")" || return 1
  printf '%s\n' "${expected}" >"${marker}" && chmod 0640 "${marker}" &&
    mv -f -- "${marker}" "${cache_file}.verified" || { rm -f -- "${marker}"; return 1; }
}
require_command() { command -v "$1" >/dev/null 2>&1 || die "Required command not found: $1"; }
emit_progress() {
  local percent="$1" code="$2" message="$3" fd="${ONEINSTACK_PROGRESS_FD:-}"
  [[ "${fd}" =~ ^[0-9]+$ ]] || return 0
  message="${message//\\/\\\\}"; message="${message//\"/\\\"}"; message="${message//$'\n'/ }"
  # The Panel runner reserves the progress descriptor as a write-only FD.
  # shellcheck disable=SC2261
  printf '{"type":"progress","percent":%s,"code":"%s","message":"%s"}\n' \
    "${percent}" "${code}" "${message}" >&"${fd}" 2>/dev/null || true
}
require_root() { [[ "$(id -u)" -eq 0 ]] || die "This action must run as root."; }
validate_path() {
  local value="$1" label="$2"
  [[ "${value}" != *[$'\n\r\t']* && "${value}" != *'"'* && "${value}" != *'\'* && "${value}" != *'$'* && "${value}" != *'%'* ]] ||
    die "${label} contains unsupported unit or configuration metacharacters."
  [[ "${value}" == /* && "$(realpath -m -- "${value}")" == "${value}" ]] || die "${label} must be a normalized absolute path."
  case "${value}" in /|/usr|/usr/local|/etc|/var|/data|/home|/root) die "${label} is too broad: ${value}" ;; esac
}
architecture_name() {
  case "$(uname -m)" in
    x86_64) printf 'amd64' ;;
    aarch64|arm64) printf 'arm64' ;;
    *) die "Unsupported CPU architecture: $(uname -m)" ;;
  esac
}
glibc_is_older_than_228() {
  local version major minor
  require_command ldd
  version="$(LC_ALL=C ldd --version 2>&1 | awk 'NR == 1 { for (i = 1; i <= NF; i++) if ($i ~ /^[0-9]+\.[0-9]+$/) { print $i; exit } }')"
  [[ "${version}" =~ ^[0-9]+\.[0-9]+$ ]] || die "Cannot determine the host glibc version."
  IFS='.' read -r major minor <<<"${version}"
  (( major < 2 || (major == 2 && minor < 28) ))
}
select_source() {
  local architecture
  architecture="$(architecture_name)"
  # The artifact name is derived only after the component has validated the
  # requested 8.0.x version. Every download is verified by a pinned SHA-256
  # when available, otherwise by MySQL's detached signature and pinned key.
  case "${architecture}" in
    amd64)
      if glibc_is_older_than_228; then
        # CentOS 7 ships glibc 2.17 and cannot load the glibc2.28 build.
        source_url="https://cdn.mysql.com/Downloads/MySQL-8.0/mysql-${software_version}-linux-glibc2.17-x86_64.tar.xz"
      else
        source_url="https://cdn.mysql.com/Downloads/MySQL-8.0/mysql-${software_version}-linux-glibc2.28-x86_64.tar.xz"
      fi
      ;;
    arm64)
      if glibc_is_older_than_228; then
        die "MySQL ${software_version} does not provide a verified ARM64 binary for glibc older than 2.28."
      fi
      source_url="https://cdn.mysql.com/Downloads/MySQL-8.0/mysql-${software_version}-linux-glibc2.28-aarch64.tar.xz"
      ;;
  esac
  source_archive="${source_url##*/}"
  source_signature_url="${source_url}.asc"
  source_fingerprint="BCA43417C3B485DD128EC6D4B7B3B788A8D3785C"
  source_sha256=""
  if [[ "${software_version}" == "8.0.46" ]]; then
    # All three exact official archives were verified against the pinned
    # MySQL publisher key before these SHA-256 values were recorded.
    case "${architecture}" in
      amd64)
        if [[ "${source_url}" == *glibc2.17* ]]; then
          source_sha256="8bb77fac782227a8a250f5e5d7bd9ebb7449b208220b642308844f5fb9ab7cb0"
        else
          source_sha256="0fcdb2e88b5bb151118420745070a34621463dd85a50e1eacd7c3aa1b9d1f4a2"
        fi
        ;;
      arm64) source_sha256="49cda0de886b021df1c2e3e382164ca3c61e93e7e5c4ee90849e13862e30dd7f" ;;
    esac
  fi
}
load_persisted_parameters() {
  local persisted="${state_dir}/install-parameters" key value marker
  [[ -r "${persisted}" ]] || return 0
  while IFS='=' read -r key value; do
    marker="ONEINSTACK_PARAMETER_${key}_EXPLICIT"
    case "${key}" in
      MYSQL_PORT) [[ "${!marker:-false}" == true ]] || mysql_port="${value}" ;;
      MYSQL_BIND_ADDRESS) [[ "${!marker:-false}" == true ]] || bind_address="${value}" ;;
      MYSQL_USERNAME) [[ "${!marker:-false}" == true ]] || mysql_username="${value}" ;;
      INSTALL_DIR) [[ "${!marker:-false}" == true ]] || install_dir="${value}" ;;
      DATA_DIR) [[ "${!marker:-false}" == true ]] || data_dir="${value}" ;;
      LOG_DIR) [[ "${!marker:-false}" == true ]] || log_dir="${value}" ;;
      RUN_USER) [[ "${!marker:-false}" == true ]] || run_user="${value}" ;;
      RUN_GROUP) [[ "${!marker:-false}" == true ]] || run_group="${value}" ;;
    esac
  done <"${persisted}"
}
reject_immutable_runtime_changes() {
  local persisted="${state_dir}/install-parameters" key value marker current
  [[ -f "${state_dir}/version" && -r "${persisted}" ]] || return 0
  while IFS='=' read -r key value; do
    case "${key}" in
      INSTALL_DIR) current="${install_dir}" ;;
      DATA_DIR) current="${data_dir}" ;;
      LOG_DIR) current="${log_dir}" ;;
      RUN_USER) current="${run_user}" ;;
      RUN_GROUP) current="${run_group}" ;;
      *) continue ;;
    esac
    marker="ONEINSTACK_PARAMETER_${key}_EXPLICIT"
    if [[ "${!marker:-false}" == true && "${current}" != "${value}" ]]; then
      die "${key} cannot change during an upgrade; reinstall the component to change its runtime identity."
    fi
  done <"${persisted}"
}
mysql_common_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
if [[ "${BASH_SOURCE[1]:-}" != "$0" || "$(realpath -m -- "${BASH_SOURCE[1]:-/}")" != "${mysql_common_dir}/build-offline-bundle.sh" ]]; then
  load_persisted_parameters
fi
has_systemd() { command -v systemctl >/dev/null 2>&1 && [[ -d /run/systemd/system ]]; }
service_is_active() {
  if has_systemd; then systemctl is-active --quiet mysql.service 2>/dev/null; return; fi
  [[ -r "${data_dir}/mysqld.pid" ]] && kill -0 "$(cat "${data_dir}/mysqld.pid")" 2>/dev/null
}
wait_for_mysql_ready() {
  local deadline=$((SECONDS + 120))
  while ((SECONDS < deadline)); do
    if [[ -S /run/mysqld/mysqld.sock ]] &&
      MYSQL_TEST_LOGIN_FILE=/dev/null "${install_dir}/bin/mysqladmin" --no-defaults \
        --protocol=socket --socket=/run/mysqld/mysqld.sock --connect-timeout=2 ping >/dev/null 2>&1; then
      return 0
    fi
    service_is_active || die "MySQL service exited before becoming ready."
    sleep 1
  done
  die "MySQL did not become ready within 120 seconds."
}
service_start() {
  has_systemd || die "MYSQL_INIT_SYSTEM_UNSUPPORTED: Safe service mutation requires systemd."
  require_command timeout
  timeout 15 systemctl daemon-reload || die "MYSQL_SERVICE_STATE_UNAVAILABLE: Cannot reload the managed service definition."
  mysql_assert_unit_ownership
  timeout 930 systemctl start mysql.service || die "MYSQL_SERVICE_START_FAILED: The managed service did not start."
  wait_for_mysql_ready
  mysql_assert_unit_ownership
}
# Read the same named systemd property on systemd 219 and newer releases.
# --value was introduced after CentOS 7; retain failures instead of guessing.
mysql_systemd_property() {
  local unit="$1" property="$2" result
  result="$(timeout 15 systemctl show --all "$unit" --property="$property")" || return 1
  # systemd 219 omits empty array properties even with --all, and prints
  # nonempty EnvironmentFiles entries under the singular EnvironmentFile key.
  if [[ "$property" == EnvironmentFiles ]]; then
    [[ -z "$result" || "$result" == EnvironmentFiles=* || "$result" == EnvironmentFile=* ]] || return 1
    printf '%s' "$result"
    return 0
  fi
  [[ "$property" != ExecStart || -n "$result" ]] || return 0
  [[ "$result" == "$property="* && "$result" != *$'\n'* ]] || return 1
  printf '%s' "${result#*=}"
}

service_stop() {
  if has_systemd; then
    require_command timeout
    if [[ "$(mysql_systemd_property mysql.service LoadState)" == not-found ]]; then
      return 0
    fi
    mysql_assert_unit_ownership
    timeout 120 systemctl stop mysql.service ||
      die "MYSQL_SERVICE_STOP_FAILED: The service did not stop; program and recovery files were preserved."
    local active_state main_pid
    active_state="$(mysql_systemd_property mysql.service ActiveState)" ||
      die "MYSQL_SERVICE_STATE_UNAVAILABLE: Cannot verify the stopped service."
    main_pid="$(mysql_systemd_property mysql.service MainPID)" ||
      die "MYSQL_SERVICE_STATE_UNAVAILABLE: Cannot verify the stopped process."
    [[ ( "${active_state}" == inactive || "${active_state}" == failed ) && "${main_pid}" == 0 ]] ||
      die "MYSQL_SERVICE_STOP_FAILED: The process remains active; program files were preserved."
  else
    die "MYSQL_INIT_SYSTEM_UNSUPPORTED: Safe service mutation requires systemd."
  fi
}

service_restart() { service_stop; service_start; }
service_status_value() {
  local property="$1"
  if has_systemd; then
    local unit value
    for unit in mysql.service mysqld.service; do
      value="$(mysql_systemd_property "${unit}" "${property}" 2>/dev/null || true)"
      if [[ -n "${value}" && "${value}" != "not-found" ]]; then
        printf '%s' "${value}"
        return 0
      fi
    done
    return 0
  elif [[ "${property}" == "ActiveState" ]] && service_is_active; then
    printf 'active'
  else
    printf 'inactive'
  fi
}
verify_existing_database_password() {
  [[ -d "${data_dir}/mysql" && -n "${mysql_password}" ]] || return 0
  local mysql_client client_file login_path_file output
  mysql_client="${install_dir}/bin/mysql"
  if [[ ! -x "${mysql_client}" ]]; then
    mysql_client="$(command -v mysql || true)"
  fi
  [[ -x "${mysql_client}" ]] || return 0
  client_file="$(mktemp "${TMPDIR:-/tmp}/oneinstack-mysql-precheck.XXXXXX")"
  login_path_file="$(mktemp "${TMPDIR:-/tmp}/oneinstack-mysql-login.XXXXXX")"
  chmod 0600 "${client_file}"
  chmod 0600 "${login_path_file}"
  cat >"${client_file}" <<EOF
[client]
user=root
password='${mysql_password}'
host=127.0.0.1
port=${mysql_port}
protocol=tcp
get-server-public-key
EOF
  if output="$(MYSQL_TEST_LOGIN_FILE="${login_path_file}" "${mysql_client}" \
    --defaults-file="${client_file}" --user=root --host=127.0.0.1 \
    --port="${mysql_port}" --protocol=tcp \
    --batch --skip-column-names --execute="SELECT 1; SELECT IF(COUNT(*) = 1 AND COALESCE(MAX(ssl_type), '') = '', 'ONEINSTACK_SOCKET_ACCOUNT_OK', 'ONEINSTACK_ACCOUNT_TLS_REQUIRED') FROM mysql.user WHERE User = 'root' AND Host = 'localhost'" 2>&1)"; then
    rm -f -- "${client_file}"
    rm -f -- "${login_path_file}"
    grep -Fxq "1" <<<"${output}" ||
      die "Existing MySQL data directory could not be verified with the supplied root password."
    # TCP can authenticate root@127.0.0.1 while the managed Unix socket
    # authenticates root@localhost. Inspect that exact local account's policy,
    # rather than treating CURRENT_USER() on TCP as the socket identity.
    # Preserve that policy and refuse before installing or stopping the server.
    grep -Fxq "ONEINSTACK_SOCKET_ACCOUNT_OK" <<<"${output}" ||
      die "MYSQL_ACCOUNT_TLS_POLICY_UNQUALIFIED: The local root@localhost account's TLS/client-certificate policy is not qualified for Panel's managed socket connection. Existing account policy, data, configuration and service were preserved."
    return 0
  fi
  rm -f -- "${client_file}"
  rm -f -- "${login_path_file}"
  if grep -Eqi "access denied|authentication plugin|using password" <<<"${output}"; then
    if existing_root_password_reset_authorized; then
      emit_progress 92 password_reset.authorized "已有 MySQL root 密码验证失败，将按显式确认执行受控重置"
      return 0
    fi
    die "Existing MySQL data directory was found, but the supplied root password was rejected. Use the current root password to repair this instance."
  fi
  # A genuinely stopped managed database remains supported. Query/permission
  # errors on a reachable server must not silently skip account-policy checks.
  if grep -Eq 'ERROR (2002|2003)\b' <<<"${output}" && ! service_is_active; then
    return 0
  fi
  die "MYSQL_ACCOUNT_POLICY_UNAVAILABLE: Cannot verify the existing root account transport policy. No installation files or service controls were changed."
}
existing_root_password_reset_authorized() {
  [[ "${reset_existing_root_password}" == true &&
    "${reset_existing_root_password_confirm}" == true ]]
}
recover_existing_root_password() (
  existing_root_password_reset_authorized ||
    die "Resetting an existing MySQL root password requires both explicit confirmation parameters."
  [[ -d "${data_dir}/mysql" ]] || die "Existing MySQL data directory is unavailable for password recovery."
  [[ -n "${mysql_password}" ]] || die "MYSQL_PASSWORD is required for MySQL root password recovery."
  [[ -x "${install_dir}/bin/mysqld" && -x "${install_dir}/bin/mysql" ]] ||
    die "MySQL recovery binaries are unavailable."

  # Keep recovery state outside mysql.service's RuntimeDirectory. CentOS 7's
  # systemd 219 fails with status=233/RUNTIME_DIRECTORY when /run/mysqld was
  # recreated by the recovery process before the managed service restarts.
  local recovery_dir="/run/oneinstack-mysql-recovery"
  local recovery_socket="${recovery_dir}/mysql.sock"
  local recovery_pid_file="${recovery_dir}/mysqld.pid"
  local recovery_log="${log_dir}/mysql-recovery.log"
  local recovery_client_file=""
  local recovery_pid="" ready=false output

  # shellcheck disable=SC2329 # Invoked indirectly by the EXIT trap below.
  cleanup_recovery_instance() {
    local exit_status="$?"
    trap - EXIT
    if [[ -n "${recovery_pid}" ]] && kill -0 "${recovery_pid}" 2>/dev/null; then
      kill "${recovery_pid}" 2>/dev/null || true
      wait "${recovery_pid}" 2>/dev/null || true
    fi
    [[ -z "${recovery_client_file}" ]] || rm -f -- "${recovery_client_file}"
    rm -rf -- "${recovery_dir}"
    exit "${exit_status}"
  }
  trap cleanup_recovery_instance EXIT

  emit_progress 94 recover_root_password "正在通过隔离的本地 MySQL 实例重置 root 密码"
  service_stop
  for _ in $(seq 1 30); do
    service_is_active || break
    sleep 1
  done
  service_is_active && die "MySQL service did not stop before root password recovery."

  rm -rf -- "${recovery_dir}"
  install -d -o "${run_user}" -g "${run_group}" -m 0700 -- "${recovery_dir}"
  install -d -o "${run_user}" -g "${run_group}" -m 0750 -- "${log_dir}"
  "${install_dir}/bin/mysqld" \
    --defaults-file="${config_file}" \
    --user="${run_user}" \
    --skip-grant-tables \
    --skip-networking \
    --socket="${recovery_socket}" \
    --pid-file="${recovery_pid_file}" \
    --log-error="${recovery_log}" \
    >/dev/null 2>&1 &
  recovery_pid="$!"
  for _ in $(seq 1 60); do
    if [[ -S "${recovery_socket}" ]]; then
      ready=true
      break
    fi
    kill -0 "${recovery_pid}" 2>/dev/null || break
    sleep 1
  done
  if [[ "${ready}" != true ]]; then
    die "MySQL recovery socket was not ready; the existing data was not modified."
  fi

  if ! output="$("${install_dir}/bin/mysql" \
    --no-defaults \
    --protocol=socket \
    --socket="${recovery_socket}" \
    -uroot <<EOF
FLUSH PRIVILEGES;
CREATE USER IF NOT EXISTS 'root'@'localhost' IDENTIFIED BY '${mysql_password}';
ALTER USER 'root'@'localhost' IDENTIFIED BY '${mysql_password}';
CREATE USER IF NOT EXISTS 'root'@'127.0.0.1' IDENTIFIED BY '${mysql_password}';
ALTER USER 'root'@'127.0.0.1' IDENTIFIED BY '${mysql_password}';
GRANT ALL PRIVILEGES ON *.* TO 'root'@'localhost' WITH GRANT OPTION;
GRANT ALL PRIVILEGES ON *.* TO 'root'@'127.0.0.1' WITH GRANT OPTION;
FLUSH PRIVILEGES;
EOF
  )"; then
    [[ -z "${output}" ]] || printf '%s\n' "${output}" >&2
    die "MySQL root password recovery failed."
  fi

  recovery_client_file="$(mktemp "${state_dir}/recovery-client.XXXXXX")"
  chmod 0600 "${recovery_client_file}"
  cat >"${recovery_client_file}" <<EOF
[client]
user=root
password='${mysql_password}'
socket=${recovery_socket}
protocol=socket
EOF
  if ! "${install_dir}/bin/mysqladmin" --defaults-file="${recovery_client_file}" shutdown >/dev/null 2>&1; then
    kill "${recovery_pid}" 2>/dev/null || true
  fi
  wait "${recovery_pid}" 2>/dev/null || true
  recovery_pid=""
  rm -f -- "${recovery_client_file}"
  recovery_client_file=""
  rm -rf -- "${recovery_dir}"

  service_start
  ready=false
  for _ in $(seq 1 120); do
    if [[ -S /run/mysqld/mysqld.sock ]] && service_is_active; then
      ready=true
      break
    fi
    service_is_active || break
    sleep 1
  done
  [[ "${ready}" == true ]] || die "MySQL did not restart after root password recovery."
  emit_progress 96 recover_root_password.completed "MySQL root 密码已完成受控重置"
)
write_install_parameters() {
  local destination="$1"
  [[ -f "${destination}" && ! -L "${destination}" ]] || die "MYSQL_PARAMETER_CANDIDATE_INVALID: The parameter staging file is unavailable."
  {
    printf 'SOFTWARE_VERSION=%s\n' "${software_version}"
    printf 'MYSQL_PORT=%s\n' "${mysql_port}"
    printf 'MYSQL_BIND_ADDRESS=%s\n' "${bind_address}"
    printf 'MYSQL_USERNAME=%s\n' "${mysql_username}"
    printf 'INSTALL_DIR=%s\n' "${install_dir}"
    printf 'DATA_DIR=%s\n' "${data_dir}"
    printf 'LOG_DIR=%s\n' "${log_dir}"
    printf 'RUN_USER=%s\n' "${run_user}"
    printf 'RUN_GROUP=%s\n' "${run_group}"
  } >"${destination}"
  chmod 0600 "${destination}"
}
persist_install_parameters() {
  [[ -d "${state_dir}" ]] || install -d -m 0750 -- "${state_dir}"
  local temporary
  temporary="$(mktemp "${state_dir}/.install-parameters.XXXXXX")"
  write_install_parameters "${temporary}"
  mv -f -- "${temporary}" "${install_parameters_file}"
}

validate_inputs() {
  if [[ -n "${MYSQL_BUFFER_POOL_MIB:-}" ]]; then
    [[ "${MYSQL_BUFFER_POOL_MIB}" =~ ^[1-9][0-9]{0,6}$ && "${MYSQL_BUFFER_POOL_MIB}" -ge 128 && "${MYSQL_BUFFER_POOL_MIB}" -le 1048576 ]] ||
      die "Invalid mysql-buffer-pool-mib."
  fi
	[[ "${software_version}" == "8.0.46" ]] || die "Unsupported MySQL version: ${software_version}; only the Center-published exact release 8.0.46 is supported."
	patch_version="${software_version}"
	[[ "${install_mode}" == "center" || "${install_mode}" == "offline" ]] || die "ONEINSTACK_INSTALL_MODE must be center or offline."
	if [[ "${install_mode}" == "offline" ]]; then
		[[ -n "${offline_package_path}" && "${offline_package_path}" == /* &&
			"$(realpath -m -- "${offline_package_path}")" == "${offline_package_path}" ]] ||
			die "Offline installation requires a normalized absolute Bundle path."
	elif [[ -n "${offline_package_path}" ]]; then
		die "Offline Bundle path cannot be used in Center mode."
	fi
	[[ "${mysql_port}" =~ ^[0-9]+$ && "${mysql_port}" -ge 1 && "${mysql_port}" -le 65535 ]] || die "Invalid MYSQL_PORT."
	[[ "${bind_address}" =~ ^[0-9a-fA-F:.]+$ ]] || die "MYSQL_BIND_ADDRESS must be an IP address."
	[[ -z "${mysql_password}" || "${mysql_password}" =~ ^[A-Za-z0-9_@%+=:,.!#?-]{12,128}$ ]] || die "MYSQL_PASSWORD must be 12-128 safe characters."
	[[ "${mysql_username}" =~ ^[a-z_][a-z0-9_-]{0,31}$ ]] || die "MYSQL_USERNAME is invalid."
	[[ "${migrate_external}" == true || "${migrate_external}" == false ]] || die "MIGRATE_EXTERNAL_MYSQL must be true or false."
	[[ "${migrate_external_confirm}" == true || "${migrate_external_confirm}" == false ]] || die "MIGRATE_EXTERNAL_CONFIRM must be true or false."
	[[ "${reset_existing_root_password}" == true || "${reset_existing_root_password}" == false ]] || die "RESET_EXISTING_ROOT_PASSWORD must be true or false."
	[[ "${reset_existing_root_password_confirm}" == true || "${reset_existing_root_password_confirm}" == false ]] || die "RESET_EXISTING_ROOT_PASSWORD_CONFIRM must be true or false."
	[[ "${run_user}" =~ ^[a-z_][a-z0-9_-]{0,31}$ ]] || die "RUN_USER is invalid."
	[[ "${run_group}" =~ ^[a-z_][a-z0-9_-]{0,31}$ ]] || die "RUN_GROUP is invalid."
	validate_path "${install_dir}" INSTALL_DIR; validate_path "${data_dir}" DATA_DIR; validate_path "${log_dir}" LOG_DIR
	validate_path "${state_root}" ONEINSTACK_COMPONENT_STATE
	select_source
}
check_host() {
	[[ -r /etc/os-release ]] || die "Cannot identify the Linux distribution."
	local os_id os_version
	# shellcheck disable=SC1091
	source /etc/os-release
	system_id="${ID:-}"
	system_version="${VERSION_ID:-}"
	os_id="${system_id}"
	os_version="${system_version}"
	case "${os_id}" in
		ubuntu) case "${os_version}" in 22.04|24.04|26.04) ;; *) die "Unsupported Ubuntu release: ${os_version:-unknown}" ;; esac ;;
		debian) case "${os_version}" in 11|12|13) ;; *) die "Unsupported Debian release: ${os_version:-unknown}" ;; esac ;;
		rhel|rocky|almalinux|ol) case "${os_version%%.*}" in 8|9|10) ;; *) die "Unsupported Enterprise Linux release: ${os_version:-unknown}" ;; esac ;;
		centos) case "${os_version%%.*}" in 7|8|9|10) ;; *) die "Unsupported CentOS release: ${os_version:-unknown}" ;; esac ;;
		fedora|opensuse-leap|opensuse-tumbleweed|opensuse) ;;
		sles) case "${os_version%%.*}" in 15|16) ;; *) die "Unsupported SLES release: ${os_version:-unknown}" ;; esac ;;
		amzn) [[ "${os_version}" == "2023" ]] || die "Unsupported Amazon Linux release: ${os_version:-unknown}" ;;
		*) die "Unsupported Linux distribution: ${os_id:-unknown}" ;;
	esac
	host_arch="$(architecture_name)"
	if command -v apt-get >/dev/null 2>&1; then package_manager="apt"
	elif command -v dnf >/dev/null 2>&1; then package_manager="dnf"
	elif command -v yum >/dev/null 2>&1; then package_manager="yum"
	elif command -v zypper >/dev/null 2>&1; then package_manager="zypper"
	else die "No supported package manager (apt, dnf, yum, or zypper) was found."; fi
}
docker_apt_sources() {
  local source_file
  for source_file in /etc/apt/sources.list /etc/apt/sources.list.d/*; do
    [[ -f "${source_file}" ]] || continue
    if grep -Eiq '^[[:space:]]*(deb|URIs:).*download\.docker\.com/linux/' "${source_file}" 2>/dev/null; then
      printf '%s\n' "${source_file}"
    fi
  done
}
copy_apt_source_without_docker() {
  local source_file="$1" target_file="$2"
  case "${source_file}" in
    *.list)
      sed -E '/^[[:space:]]*deb(-src)?([[:space:]]|\[).*download\.docker\.com\/linux\//d' \
        "${source_file}" >"${target_file}"
      ;;
    *.sources)
      awk 'BEGIN { RS=""; ORS="\n\n" } $0 !~ /download\.docker\.com\/linux\// { print }' \
        "${source_file}" >"${target_file}"
      ;;
    *)
      cp -a -- "${source_file}" "${target_file}"
      ;;
  esac
}
apt_update_without_docker_source() (
  set -Eeuo pipefail
  local source_dir source_list source_file target_file
  source_dir="$(mktemp -d)"
  trap 'rm -rf -- "${source_dir}"' EXIT
  source_list="${source_dir}/sources.list"
  if [[ -f /etc/apt/sources.list ]]; then
    copy_apt_source_without_docker /etc/apt/sources.list "${source_list}"
  else
    : >"${source_list}"
  fi
  for source_file in /etc/apt/sources.list.d/*.list /etc/apt/sources.list.d/*.sources; do
    [[ -f "${source_file}" ]] || continue
    target_file="${source_dir}/$(basename -- "${source_file}")"
    copy_apt_source_without_docker "${source_file}" "${target_file}"
  done
  apt-get update \
    -o "Dir::Etc::sourcelist=${source_list}" \
    -o "Dir::Etc::sourceparts=${source_dir}/"
)
apt_update_for_mysql() {
  local docker_sources=()
  mapfile -t docker_sources < <(docker_apt_sources)
  if ((${#docker_sources[@]} > 0)); then
    emit_progress 6 apt.repository.filtered "检测到 Docker APT 源，已隔离其源配置以更新 MySQL 依赖"
    apt_update_without_docker_source
  else
    apt-get update
  fi
}
install_dependencies() {
	if [[ "${install_mode}" == "offline" ]]; then
		install_dependencies_offline
		return
	fi
	local manager
	if command -v apt-get >/dev/null 2>&1; then
		export DEBIAN_FRONTEND=noninteractive
		apt_update_for_mysql
		local aio_package
		for aio_package in libaio1 libaio1t64; do
			# APT localizes the Candidate field and its empty placeholder.
			if LC_ALL=C apt-cache policy "${aio_package}" |
				awk '$1 == "Candidate:" && NF >= 2 && $2 != "(none)" {available=1} END {exit !available}'; then
			apt-get install -y --no-install-recommends acl attr ca-certificates curl util-linux gnupg "${aio_package}" iproute2 libncurses6 libnuma1 libtinfo6 xz-utils python3-apt
				return
			fi
		done
		die "MySQL requires an APT candidate for libaio1 or libaio1t64. Check enabled repositories and APT pinning."
	fi
	if command -v dnf >/dev/null 2>&1; then manager=dnf
	elif command -v yum >/dev/null 2>&1; then manager=yum
	elif command -v zypper >/dev/null 2>&1; then manager=zypper
	else die "No supported package manager (apt, dnf, yum, or zypper) was found."; fi
	case "${manager}" in
		dnf|yum)
		local -a ncurses_packages=(ncurses-libs)
		# Modern RPM releases provide ABI6 in ncurses-libs; do not require
		# the retired ABI5 package there. Preserve the existing EL8 dependency.
		case "${system_id}:${system_version%%.*}" in
			rhel:8|rocky:8|almalinux:8|ol:8|centos:8)
				ncurses_packages+=(ncurses-compat-libs)
				;;
		esac
		local curl_package="curl"
		# Keep the installed RPM curl provider; swapping it may remove system packages.
		if rpm -q curl-minimal >/dev/null 2>&1 && command -v curl >/dev/null 2>&1; then
			curl_package="curl-minimal"
		fi
		"${manager}" install -y acl attr ca-certificates "${curl_package}" util-linux gnupg2 iproute libaio "${ncurses_packages[@]}" numactl-libs tar xz
		;;
		zypper)
		zypper --non-interactive install -y acl attr ca-certificates curl util-linux gpg2 iproute2 libaio1 libnuma1 ncurses6 tar xz
		;;
	esac
}
offline_package_dir() {
	[[ -n "${offline_package_path}" ]] || die "Offline installation requires ONEINSTACK_OFFLINE_PACKAGE_PATH."
	printf '%s/packages/%s/%s/%s\n' "${offline_package_path}" "${system_id}" "${system_version}" "${host_arch}"
}
validate_offline_bundle() {
  mysql_offline_profile
  mysql_guard_control_path "${offline_package_path}"
  mysql_offline_cli validate "${offline_package_path}" --software "${software_version}" --package-version "${package_version:-1.0.53}"
  local source="${offline_package_path}/artifacts/${host_arch}/${source_archive}"
  [[ -f "${source}" && -f "${source}.asc" ]] || die "MYSQL_OFFLINE_SOURCE_MISSING: The exact signed vendor archive is required."
  verify_source_checksum "${source}" || die "MYSQL_OFFLINE_SOURCE_INVALID: The vendor archive checksum does not match."
  verify_source_signature "${source}" "${source}.asc"
  mysql_offline_cli plan "${offline_package_path}" --software "${software_version}" --package-version "${package_version:-1.0.53}"
}
mysql_offline_profile() {
  [[ "${system_id}:${system_version}:${host_arch}:${package_manager}" == ubuntu:24.04:arm64:apt ]] ||
    die "MYSQL_OFFLINE_PROFILE_UNQUALIFIED: Use a signed native Bundle qualified for this exact OS release and architecture."
}
mysql_offline_cli() {
  [[ -x /usr/bin/python3 ]] || die "MYSQL_OFFLINE_BOOTSTRAP_MISSING: Native Python3 and python3-apt must be installed before importing this Bundle."
  env -u PYTHONPATH -u PYTHONHOME -u APT_CONFIG PYTHONNOUSERSITE=1 /usr/bin/python3 -I "${mysql_common_dir}/offline_apt.py" "$@"
}
prepare_t64_aio_compat() {
  local runtime_root="$1" library library_path runtime_linkage
  [[ "${package_manager}" == apt ]] || return 0
  case "${host_arch}" in amd64|arm64) ;; *) return 0 ;; esac
  require_command ldd
  # Debian/Ubuntu's time64 transition renamed the SONAME even on these
  # already-64-bit ABIs. Use only the host package's library, privately in
  # MySQL's existing $ORIGIN/../lib/private RUNPATH; never alter /usr/lib.
  runtime_linkage="$(ldd "${runtime_root}/bin/mysqld" 2>/dev/null)" ||
    die "MYSQL_LINKAGE_INSPECTION_FAILED: Cannot inspect the native vendor runtime before staging."
  grep -Eq 'libaio\.so\.1 => not found' <<<"${runtime_linkage}" || return 0
  command -v dpkg-query >/dev/null 2>&1 || return 0
  library_path="$(dpkg-query -L libaio1t64 2>/dev/null | awk '/\/libaio\.so\.1t64$/ {print; exit}')"
  [[ -n "${library_path}" && -f "${library_path}" ]] || return 0
  library="$(readlink -f -- "${library_path}")"
  [[ "$(stat -c '%u' "${library}")" == 0 ]] || die "MySQL libaio compatibility library is not root-owned."
  [[ -d "${runtime_root}/lib/private" && ! -L "${runtime_root}/lib/private" ]] ||
    die "MySQL private runtime library directory is unavailable."
  [[ ! -e "${runtime_root}/lib/private/libaio.so.1" && ! -L "${runtime_root}/lib/private/libaio.so.1" ]] ||
    die "MySQL private libaio compatibility path already exists."
  ln -s -- "${library_path}" "${runtime_root}/lib/private/libaio.so.1"
  emit_progress 64 runtime.libaio.compat "已在 MySQL 私有库目录适配主机 libaio1t64"
}
install_dependencies_offline() {
  mysql_offline_profile
  mysql_offline_cli install "${offline_package_path}" --software "${software_version}" --package-version "${package_version:-1.0.53}"
}
ensure_account() {
	getent group "${run_group}" >/dev/null || groupadd --system "${run_group}"
	id "${run_user}" >/dev/null 2>&1 || useradd --system --gid "${run_group}" --home-dir "${data_dir}" --shell /usr/sbin/nologin "${run_user}"
  [[ "$(id -u "${run_user}")" != 0 ]] || die "MYSQL_RUNTIME_USER_UNSAFE: MySQL requires a non-root runtime user."
	id -nG "${run_user}" | tr ' ' '\n' | grep -Fxq "${run_group}" || usermod -a -G "${run_group}" "${run_user}"
}
record_managed_path_acl() {
  local acl_path="$1" record
  record="${run_user}"$'\t'"${acl_path}"
  [[ -d "${state_dir}" ]] || install -d -m 0750 -- "${state_dir}"
  if [[ ! -f "${managed_path_acl_file}" ]] || ! grep -Fqx -- "${record}" "${managed_path_acl_file}"; then
    printf '%s\n' "${record}" >>"${managed_path_acl_file}"
    chmod 0600 "${managed_path_acl_file}"
  fi
  if [[ -f "${rollback_dir}/transaction-started" ]] &&
    { [[ ! -f "${transaction_path_acl_file}" ]] || ! grep -Fqx -- "${record}" "${transaction_path_acl_file}"; }; then
    printf '%s\n' "${record}" >>"${transaction_path_acl_file}"
    chmod 0600 "${transaction_path_acl_file}"
  fi
}
ensure_default_data_root_access() {
  local current_acl access_mask existing_user_permissions
  if [[ "${data_dir}" != /data/* && "${log_dir}" != /data/* ]]; then
    return 0
  fi
  runtime_access_as "${run_user}" -x /data && return 0
  require_command getfacl
  require_command setfacl
  [[ "$(stat -c '%u' /data)" == 0 ]] ||
    die "MySQL cannot safely grant access to DATA_DIR because /data is not root-owned."
  if ! current_acl="$(getfacl -cp -- /data)"; then
    die "MySQL could not inspect the existing /data ACL policy."
  fi
  existing_user_permissions="$(awk -F: -v user="${run_user}" '$1 == "user" && $2 == user {print $3; exit}' <<<"${current_acl}")"
  [[ -z "${existing_user_permissions}" ]] ||
    die "MySQL cannot safely replace the existing ACL entry for its runtime user on /data."
  access_mask="$(awk -F: '$1 == "mask" && $2 == "" {print $3; exit}' <<<"${current_acl}")"
  if [[ -n "${access_mask}" ]]; then
    [[ "${access_mask}" == *x* ]] ||
      die "MySQL cannot safely grant access to DATA_DIR because the existing /data ACL mask denies traversal."
    setfacl --no-mask -m "u:${run_user}:--x" -- /data ||
      die "MySQL could not grant its runtime user traverse access to /data."
  else
    setfacl -m "u:${run_user}:--x" -- /data ||
      die "MySQL could not grant its runtime user traverse access to /data."
  fi
  record_managed_path_acl /data
  runtime_access_as "${run_user}" -x /data ||
    die "MySQL could not grant its runtime user traverse access to /data."
  emit_progress 10 permissions.data_root.applied "已为 MySQL 运行账户授予数据根目录最小穿越权限"
}
remove_managed_path_acl_entries() {
  local records_file="$1" acl_user acl_path current_permissions
  [[ -f "${records_file}" ]] || return 0
  if ! command -v getfacl >/dev/null 2>&1 || ! command -v setfacl >/dev/null 2>&1; then
    printf 'WARNING: managed MySQL path ACL could not be restored because ACL tools are unavailable.\n' >&2
    return 0
  fi
  while IFS=$'\t' read -r acl_user acl_path; do
    [[ "${acl_user}" =~ ^[a-z_][a-z0-9_-]{0,31}$ && "${acl_path}" == /data ]] || continue
    [[ -d "${acl_path}" ]] || continue
    current_permissions="$(getfacl -cp -- "${acl_path}" 2>/dev/null | awk -F: -v user="${acl_user}" '$1 == "user" && $2 == user {print $3; exit}' || true)"
    if [[ "${current_permissions}" == "--x" ]]; then
      setfacl --no-mask -x "u:${acl_user}" -- "${acl_path}" ||
        printf 'WARNING: managed MySQL path ACL could not be restored for %s.\n' "${acl_path}" >&2
    elif [[ -n "${current_permissions}" ]]; then
      printf 'WARNING: managed MySQL path ACL for %s was changed externally and was preserved.\n' "${acl_path}" >&2
    fi
  done <"${records_file}"
}
restore_transaction_path_acl() {
  local temporary record
  [[ -f "${transaction_path_acl_file}" ]] || return 0
  remove_managed_path_acl_entries "${transaction_path_acl_file}"
  if [[ -f "${managed_path_acl_file}" ]]; then
    temporary="$(mktemp "${state_dir}/.managed-path-acl.XXXXXX")"
    while IFS= read -r record; do
      grep -Fqx -- "${record}" "${transaction_path_acl_file}" || printf '%s\n' "${record}" >>"${temporary}"
    done <"${managed_path_acl_file}"
    if [[ -s "${temporary}" ]]; then
      chmod 0600 "${temporary}"
      mv -f -- "${temporary}" "${managed_path_acl_file}"
    else
      rm -f -- "${temporary}" "${managed_path_acl_file}"
    fi
  fi
}
normalize_runtime_permissions() {
  ensure_account
  local directory
  for directory in "${data_dir}" "${log_dir}"; do
    [[ -d "${directory}" ]] || install -d -o "${run_user}" -g "${run_group}" -m 0750 -- "${directory}"
    if [[ ! -f "${state_dir}/version" && -z "$(find "${directory}" -mindepth 1 -maxdepth 1 -print -quit)" ]]; then
      chown "${run_user}:${run_group}" -- "${directory}"
      chmod 0750 -- "${directory}"
    fi
  done
  emit_progress 58 permissions.runtime.applied "MySQL runtime paths checked; existing database ownership was preserved."
}

verify_runtime_permissions() {
  require_command runuser
	runtime_access_as "${run_user}" -x "${install_dir}/bin/mysqld" ||
    die "MySQL runtime user cannot execute the managed server binary."
	runtime_access_as "${run_user}" -x "$(dirname -- "${data_dir}")" ||
    die "MySQL runtime user cannot traverse the DATA_DIR parent path."
	runtime_access_as "${run_user}" -r "${data_dir}" ||
    die "MySQL runtime user cannot read the managed data directory."
	runtime_access_as "${run_user}" -w "${data_dir}" ||
    die "MySQL runtime user cannot write the managed data directory."
	runtime_access_as "${run_user}" -x "$(dirname -- "${log_dir}")" ||
    die "MySQL runtime user cannot traverse the LOG_DIR parent path."
	runtime_access_as "${run_user}" -w "${log_dir}" ||
    die "MySQL runtime user cannot write the managed log directory."
  emit_progress 10 permissions.runtime.verified "MySQL runtime access verified as the mysql user"
}
managed_installation_present() {
  [[ -f "${state_dir}/version" &&
    -x "${install_dir}/bin/mysqld" &&
    -d "${data_dir}/mysql" ]]
}
external_mysql_detected() {
  managed_installation_present && return 1
  [[ ! -f "${state_dir}/version" ]] &&
    { command -v mysqld >/dev/null 2>&1 || command -v mariadbd >/dev/null 2>&1 ||
      [[ -d /var/lib/mysql ]] ||
      dpkg-query -W -f='${Status}' mysql-server 2>/dev/null | grep -Fq 'install ok installed' ||
      rpm_server_package_detected; }
}
rpm_server_package_detected() {
  local package
  while IFS= read -r package; do
    case "${package}" in
      mysql-server-*|mysql-community-server-*|mariadb-server-*|MariaDB-server-*|percona-server-server-*|Percona-Server-server-*)
        return 0
        ;;
    esac
  done < <(rpm -qa 2>/dev/null || true)
  return 1
}
rpm_mariadb_or_percona_server_detected() {
  local package
  while IFS= read -r package; do
    case "${package}" in
      mariadb-server-*|MariaDB-server-*|percona-server-server-*|Percona-Server-server-*)
        return 0
        ;;
    esac
  done < <(rpm -qa 2>/dev/null || true)
  return 1
}
snapshot_external_mysql() {
  external_mysql_detected || return 0
  [[ "${migrate_external}" == true && "${migrate_external_confirm}" == true ]] ||
    die "An external MySQL-compatible instance was detected; set MIGRATE_EXTERNAL_MYSQL=true and MIGRATE_EXTERNAL_CONFIRM=true to authorize controlled migration."
  if command -v mariadbd >/dev/null 2>&1 ||
    dpkg-query -W -f='${Status}' mariadb-server 2>/dev/null | grep -Fq 'install ok installed' ||
    rpm_mariadb_or_percona_server_detected; then
    die "MariaDB or Percona data cannot be migrated automatically to MySQL 8.0."
  fi
  external_binary="$(command -v mysqld || true)"
  [[ -n "${external_binary}" ]] || die "External MySQL server binary cannot be identified."
  "${external_binary}" --version 2>/dev/null | grep -Fq 'Ver 8.0' ||
    die "Only an external MySQL 8.0 installation can be migrated automatically."
  install -d -m 0700 -- "${external_migration_dir}"
  local external_data="/var/lib/mysql" package manager
  external_data="$(${external_binary} --verbose --help 2>/dev/null | awk '$1 == "datadir" {print $2; exit}')"
  [[ -n "${external_data}" ]] || external_data="/var/lib/mysql"
  external_data="$(realpath -m -- "${external_data}")"
  validate_path "${external_data}" EXTERNAL_DATA_DIR
  printf '%s\n' "${external_data}" >"${external_migration_dir}/data-path"
  : >"${external_migration_dir}/package-versions"
  if command -v dpkg-query >/dev/null 2>&1; then
    manager=apt
    dpkg-query -W -f='${binary:Package}\t${Version}\n' 2>/dev/null |
      awk '$1 ~ /^(mysql-server|mysql-client|mysql-community)/ {print}' >"${external_migration_dir}/package-versions" || true
  elif command -v rpm >/dev/null 2>&1; then
    manager=rpm
    rpm -qa --qf '%{NAME}\t%{VERSION}-%{RELEASE}\n' 'mysql*' >"${external_migration_dir}/package-versions" 2>/dev/null || true
  else
    manager=unknown
  fi
  printf '%s\n' "${manager}" >"${external_migration_dir}/package-manager"
  [[ -f /etc/mysql/my.cnf ]] && cp -a -- /etc/mysql "${external_migration_dir}/config"
  if has_systemd; then
    systemctl is-active --quiet mysql.service 2>/dev/null && : >"${external_migration_dir}/was-active" || true
    systemctl is-enabled --quiet mysql.service 2>/dev/null && : >"${external_migration_dir}/was-enabled" || true
    systemctl stop mysql.service mysqld.service 2>/dev/null || true
  fi
  emit_progress 25 migration.snapshot.created "External MySQL 8.0 package, configuration, and data-path snapshot created"
}
migrate_external_mysql_data() {
  [[ -r "${external_migration_dir}/data-path" ]] || return 0
  local external_data
  read -r external_data <"${external_migration_dir}/data-path"
  [[ "${external_data}" != "${data_dir}" ]] || return 0
  [[ -d "${external_data}/mysql" ]] || die "External MySQL data dictionary is missing."
  [[ ! -e "${data_dir}/mysql" ]] || die "Target MySQL data directory already contains a database."
  emit_progress 35 migration.data.copying "Copying external MySQL data into the managed data directory"
  install -d -o "${run_user}" -g "${run_group}" -m 0750 -- "${data_dir}"
  cp -a -- "${external_data}/." "${data_dir}/"
  chown -R "${run_user}:${run_group}" "${data_dir}"
}
commit_external_mysql() {
  [[ -r "${external_migration_dir}/data-path" ]] || return 0
  local packages=() package version external_data manager migration_dir
  if [[ -s "${external_migration_dir}/package-versions" ]]; then
    while IFS=$'\t' read -r package version; do packages+=("${package}"); done <"${external_migration_dir}/package-versions"
    read -r manager <"${external_migration_dir}/package-manager" || manager=unknown
    case "${manager}" in
      apt) ((${#packages[@]} == 0)) || DEBIAN_FRONTEND=noninteractive apt-get remove -y "${packages[@]}" ;;
      dnf|yum|zypper) ((${#packages[@]} == 0)) || "${manager}" remove -y "${packages[@]}" ;;
      *) die "Cannot safely remove the recorded external MySQL packages." ;;
    esac
  fi
  read -r external_data <"${external_migration_dir}/data-path"
  if [[ "${external_data}" != "${data_dir}" && -d "${external_data}" ]]; then
    migration_dir="${state_dir}/migrations/$(date -u +%Y%m%dT%H%M%SZ)"
    install -d -m 0700 -- "${state_dir}/migrations"
    mv -- "${external_data}" "${migration_dir}-external-data"
  fi
  emit_progress 88 migration.commit.completed "External MySQL package and data replacement committed"
}
verify_source_signature() {
  local archive="$1" signature="$2" gpg_home status_line marker status signing_fingerprint
  local created timestamp expire version reserved pubkey hash class primary_fingerprint rest
  local key_file key_verified signature_verified
  local gpg_command="gpg"
  local public_key_option=""
  command -v "${gpg_command}" >/dev/null 2>&1 || gpg_command="gpg2"
  require_command "${gpg_command}"
  # Public-key verification needs no agent. Preserve older GnuPG capability
  # paths while avoiding socket-length failures for nested offline Bundles.
  if "${gpg_command}" --dump-options 2>/dev/null | grep -Fx -- --no-autostart >/dev/null; then public_key_option=--no-autostart; fi
  gpg_home="$(mktemp -d /var/tmp/oi-mysql-gpg.XXXXXXXX)"
  chmod 0700 "${gpg_home}"
  key_file="${gpg_home}/mysql-release.key"
  [[ -f "${release_key_file}" && ! -L "${release_key_file}" ]] ||
    { rm -rf -- "${gpg_home}"; die "The bundled MySQL publisher key is missing."; }
  printf '%s  %s\n' a4bcd9f16a53cc763f87b9955dbcdced33c7aa90296b157eb6ceef0f156f4327 "${release_key_file}" |
    sha256sum --check --status ||
    { rm -rf -- "${gpg_home}"; die "The bundled MySQL publisher key checksum is invalid."; }
  cp -- "${release_key_file}" "${key_file}"
  "${gpg_command}" ${public_key_option:+"${public_key_option}"} --no-options --batch --homedir "${gpg_home}" --no-auto-key-retrieve --import "${key_file}" >/dev/null 2>&1 || {
    rm -rf -- "${gpg_home}"
    die "MYSQL_SIGNATURE_KEY_IMPORT_FAILED: Cannot inspect the bundled publisher key; no key was fetched or trust policy changed."
  }
  key_verified=false
  while IFS= read -r status_line; do
    [[ "${status_line}" == "${source_fingerprint}" ]] && key_verified=true
  done < <("${gpg_command}" ${public_key_option:+"${public_key_option}"} --no-options --batch --homedir "${gpg_home}" --with-colons --fingerprint 2>/dev/null | awk -F: '$1 == "fpr" {print $10}')
  [[ "${key_verified}" == true ]] || { rm -rf -- "${gpg_home}"; die "MySQL release signing key fingerprint verification failed."; }
  status_line="$("${gpg_command}" ${public_key_option:+"${public_key_option}"} --no-options --batch --homedir "${gpg_home}" --no-auto-key-retrieve --status-fd=1 --verify "${signature}" "${archive}" 2>/dev/null)" || {
    rm -rf -- "${gpg_home}"
    die "MySQL source signature verification failed."
  }
  signature_verified=false
  while IFS=' ' read -r marker status signing_fingerprint _ _ _ _ _ _ _ _ primary_fingerprint _; do
    [[ "${marker}" == "[GNUPG:]" && "${status}" == "VALIDSIG" ]] || continue
    [[ "${signing_fingerprint}" == "${source_fingerprint}" || "${primary_fingerprint}" == "${source_fingerprint}" ]] && signature_verified=true
  done <<<"${status_line}"
  rm -rf -- "${gpg_home}"
  [[ "${signature_verified}" == true ]] || die "MySQL source signature fingerprint verification failed."
}
verify_source_checksum() {
  local archive="$1"
  [[ -z "${source_sha256}" ]] ||
    printf '%s  %s\n' "${source_sha256}" "${archive}" | sha256sum --check --status
}
download_verified() (
  acquire_artifact_cache_lock
  local destination="$1"
  local cache_dir="/var/cache/oneinstack/downloads"
  local architecture cache_file signature_cache temporary_cache="" temporary_signature=""
  select_source
  { [[ -n "${source_sha256}" ]] ||
    [[ -n "${source_signature_url}" && -n "${source_fingerprint}" ]]; } ||
    die "MySQL source signature verification is not configured."
	architecture="$(architecture_name)"
	if [[ "${install_mode}" == "offline" ]]; then
		local offline_source="${offline_package_path}/artifacts/${architecture}/${source_archive}"
		[[ -f "${offline_source}" ]] || die "Offline MySQL source artifact is missing."
		verify_source_checksum "${offline_source}" || die "Offline MySQL archive checksum verification failed."
		verify_source_signature "${offline_source}" "${offline_source}.asc"
		cp -- "${offline_source}" "${destination}"
		return
	fi
	cache_file="${cache_dir}/mysql-${patch_version}-linux-${architecture}.tar.xz"
  signature_cache="${cache_file}.asc"
  install -d -m 0750 -- "${cache_dir}"
  if [[ -f "${cache_file}" ]] &&
    verify_source_checksum "${cache_file}" &&
    { [[ -z "${source_signature_url}" ]] || [[ -f "${signature_cache}" ]]; }; then
    if [[ -n "${source_signature_url}" ]]; then
      verify_source_signature "${cache_file}" "${signature_cache}"
    fi
    cp -- "${cache_file}" "${destination}"
    touch -c -- "${cache_file}"
    mark_artifact_cache_verified "${cache_file}" "${source_sha256}" || true
    return
  fi
  # A subshell-scoped EXIT trap also runs on errexit and verification failures,
  # without replacing the installer's work-directory cleanup trap.
  trap 'rm -f -- "${temporary_cache}" "${temporary_signature}"' EXIT
  temporary_cache="$(mktemp "${cache_file}.tmp.XXXXXX")"
  if [[ -n "${source_signature_url}" ]]; then
    temporary_signature="$(mktemp "${signature_cache}.tmp.XXXXXX")"
  fi
  curl --proto '=https' --tlsv1.2 --fail --location --retry 3 \
    --connect-timeout 20 --output "${temporary_cache}" "${source_url}" || {
      local download_status=$?
      echo "ERROR: MYSQL_DOWNLOAD_FAILED: MySQL archive download failed (curl exit ${download_status}); check outbound HTTPS access to cdn.mysql.com:443 or use a complete verified offline Bundle." >&2
      return "${download_status}"
    }
  if [[ -n "${source_signature_url}" ]]; then
    curl --proto '=https' --tlsv1.2 --fail --location --retry 3 \
      --connect-timeout 20 --output "${temporary_signature}" "${source_signature_url}"
  fi
  verify_source_checksum "${temporary_cache}" ||
    die "MySQL archive checksum verification failed."
  if [[ -n "${source_signature_url}" ]]; then
    verify_source_signature "${temporary_cache}" "${temporary_signature}"
    chmod 0640 "${temporary_cache}" "${temporary_signature}"
  else
    chmod 0640 "${temporary_cache}"
  fi
  mv -f -- "${temporary_cache}" "${cache_file}"
  if [[ -n "${source_signature_url}" ]]; then
    mv -f -- "${temporary_signature}" "${signature_cache}"
  fi
  cp -- "${cache_file}" "${destination}"
  touch -c -- "${cache_file}"
  mark_artifact_cache_verified "${cache_file}" "${source_sha256}" || true
)

runtime_access_as() {
  local access_user="$1" access_mode="$2" access_path="$3"
  case "${access_mode}" in -r|-w|-x) ;; *) die "Unsupported runtime access check: ${access_mode}." ;; esac
  # Bash checks effective access, including named ACLs and supplementary groups.
  # Pass paths as arguments; ignore startup files and exported shell functions.
  runuser -u "${access_user}" -- /bin/bash --noprofile --norc -p -c \
    'builtin test "$1" "$2"' -- "${access_mode}" "${access_path}"
}

# Publish only this component's clients; never replace administrator binaries.
install_managed_clients() {
  local client target link
  [[ -d /usr/local/bin ]] || install -d -m 0755 -- /usr/local/bin
  [[ -d "${state_dir}" ]] || install -d -m 0750 -- "${state_dir}"
  for client in mysql mysqldump mysqladmin; do
    target="${install_dir}/bin/${client}"
    link="/usr/local/bin/${client}"
    [[ -x "${target}" && -f "${target}" ]] || die "Client binary is unavailable: ${client}."
    if [[ -e "${link}" || -L "${link}" ]]; then
      if [[ ! -L "${link}" || "$(readlink -- "${link}")" != "${target}" ]]; then
        echo "Existing ${link} was preserved; use ${target} for this component."
      fi
      continue
    fi
    ln -s -- "${target}" "${link}"
    if ! printf '%s\t%s\n' "${link}" "${target}" >>"${state_dir}/managed-clients"; then
      rm -f -- "${link}"
      die "Cannot record managed client ownership."
    fi
    if [[ -d "${rollback_dir}" ]]; then
      if ! printf '%s\t%s\n' "${link}" "${target}" >>"${rollback_dir}/clients-added"; then
        rm -f -- "${link}"
        forget_managed_client "${link}" "${target}"
        die "Cannot record client rollback ownership."
      fi
    fi
  done
}

remove_managed_clients() {
  local list="$1" link target
  [[ -f "${list}" ]] || return 0
  while IFS=$'\t' read -r link target; do
    case "${link}" in /usr/local/bin/mysql|/usr/local/bin/mysqldump|/usr/local/bin/mysqladmin) ;; *) continue ;; esac
    [[ "${target}" == "${install_dir}/bin/$(basename -- "${link}")" ]] || continue
    if [[ -L "${link}" && "$(readlink -- "${link}")" == "${target}" ]]; then rm -f -- "${link}"; fi
    forget_managed_client "${link}" "${target}"
  done <"${list}"
}

# Relinquish ownership after rollback even when an administrator replaced a link.
forget_managed_client() {
  local link="$1" target="$2" ledger="${state_dir}/managed-clients" temporary
  [[ -f "${ledger}" ]] || return 0
  temporary="$(mktemp "${state_dir}/.managed-clients.XXXXXX")"
  if ! awk -F '\t' -v link="${link}" -v target="${target}" '$1 != link || $2 != target' "${ledger}" >"${temporary}"; then
    rm -f -- "${temporary}"
    die "Cannot update managed client ownership."
  fi
  chmod 0640 -- "${temporary}"
  mv -f -- "${temporary}" "${ledger}"
}

# Task-owned controls and recovery are defined after the lifecycle helpers.
source "$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/transaction.sh"

source "$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/lifecycle.sh"

source "$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/tls.sh"
