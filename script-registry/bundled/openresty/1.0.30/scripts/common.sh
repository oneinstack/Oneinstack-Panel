#!/usr/bin/env bash
# shellcheck disable=SC1091,SC2034,SC2155,SC2317
set -Eeuo pipefail
umask 027

component_id="openresty"
package_version="1.0.30"
software_version="${SOFTWARE_VERSION:-1.31.9.1}"
openresty_port="${OPENRESTY_PORT:-80}"
install_dir="${INSTALL_DIR:-/usr/local/openresty}"
web_root="${WEB_ROOT:-/data/wwwroot}"
log_dir="${LOG_DIR:-/data/wwwlogs}"
run_user="${RUN_USER:-www}"
run_group="${RUN_GROUP:-www}"
php_fpm_socket="${PHP_FPM_SOCKET:-/dev/shm/php-cgi.sock}"
web_vhost_root="${WEB_VHOST_ROOT:-/usr/local/one/vhost}"
install_mode="${ONEINSTACK_INSTALL_MODE:-center}"
offline_package_path="${ONEINSTACK_OFFLINE_PACKAGE_PATH:-}"
source_url=""
source_signature_url="${source_url}.asc"
source_archive=""
source_sha256=""
package_manager=""
script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
component_dir="$(cd -- "${script_dir}/.." && pwd)"
openresty_release_signing_key_file="${component_dir}/keys/openresty/release.key"
openresty_release_signing_fingerprint="25451EB088460026195BD62CB550E09EA0E98066"

state_root="${ONEINSTACK_COMPONENT_STATE:-/var/lib/oneinstack/components}"
state_dir="${state_root}/${component_id}"
web_server_migration_root="${ONEINSTACK_WEB_SERVER_MIGRATION_ROOT:-/var/lib/oneinstack/web-server-migration}"
rollback_dir="${state_dir}/rollback"
managed_path_acl_file="${state_dir}/managed-path-acl"
transaction_path_acl_file="${rollback_dir}/path-acl-added"
path_acl_transaction_file=""
service_name="oneinstack-openresty"
unit_file="/etc/systemd/system/${service_name}.service"
openresty_binary="${install_dir}/nginx/sbin/nginx"
openresty_pid_file="${install_dir}/nginx/logs/nginx.pid"
external_migration_dir="${rollback_dir}/external"
legacy_service_name="nginx"
install_parameters_file="${state_dir}/install-parameters"
php_socket_access_group="oneinstack-fcgi"
managed_php_socket_members_file="${state_dir}/managed-php-socket-members"
transaction_php_socket_members_file="${rollback_dir}/php-socket-members-added"

die() { echo "ERROR: $*" >&2; exit 1; }
emit_progress() {
  local percent="$1" code="$2" message="$3" fd="${ONEINSTACK_PROGRESS_FD:-}"
  [[ "${fd}" =~ ^[0-9]+$ ]] || return 0
  message="${message//\\/\\\\}"; message="${message//\"/\\\"}"; message="${message//$'\n'/ }"
  { printf '{"type":"progress","percent":%s,"code":"%s","message":"%s"}\n' \
      "${percent}" "${code}" "${message}" >&"${fd}"; } 2>/dev/null || true
}
require_root() { [[ "$(id -u)" -eq 0 ]] || die "This action must run as root."; }
require_command() { command -v "$1" >/dev/null 2>&1 || die "Required command not found: $1"; }
# Configuration publication must preserve ACLs, arbitrary xattrs and MAC labels.
openresty_configuration_selinux_enabled() {
  [[ ! -r /sys/fs/selinux/enforce ]] || return 0
  command -v getenforce >/dev/null 2>&1 || return 1
  case "$(getenforce 2>/dev/null)" in Enforcing|Permissive) return 0 ;; esac
  return 1
}
require_openresty_configuration_metadata_support() {
  local cp_help tar_help
  cp_help="$(cp --help 2>/dev/null)" || die 'OPENRESTY_CONFIG_METADATA_UNSUPPORTED: GNU cp is required.'
  tar_help="$(tar --help 2>/dev/null)" || die 'OPENRESTY_CONFIG_METADATA_UNSUPPORTED: GNU tar is required.'
  [[ "$cp_help" == *--attributes-only* && "$cp_help" == *--preserve* &&
     "$tar_help" == *--no-recursion* && "$tar_help" == *--acls* && "$tar_help" == *--xattrs* ]] ||
    die 'OPENRESTY_CONFIG_METADATA_UNSUPPORTED: install native GNU cp/tar with ACL and xattr preservation before changing configuration.'
}
copy_openresty_configuration_file() {
  local copy_mode="$1" reference="$2" destination="$3" attributes='mode,ownership,xattr'
  local -a options=()
  case "$copy_mode" in
    full) attributes+=',timestamps'; options+=(--dereference) ;;
    attributes) options+=(--attributes-only) ;;
    *) return 64 ;;
  esac
  if openresty_configuration_selinux_enabled; then attributes+=',context'; fi
  cp "${options[@]}" --preserve="$attributes" -- "$reference" "$destination"
}
copy_openresty_configuration_tree() {
  local reference="$1" destination="$2" attributes='mode,ownership,timestamps,xattr'
  [[ -d "$reference" && ! -L "$reference" ]] || die 'OPENRESTY_CONFIG_LAYOUT_UNQUALIFIED: preserve the original configuration tree for explicit migration.'
  if openresty_configuration_selinux_enabled; then attributes+=',context'; fi
  cp -a --preserve="$attributes" -- "$reference/." "$destination/"
}

validate_identifier() { [[ "$1" =~ ^[a-z_][a-z0-9_-]{0,30}$ ]] || die "Invalid account identifier: $1"; }
normalize_web_root_parameter() {
  local value="${1%/}"
  if [[ "${value}" =~ ^/data/wwwroot(/default)+$ ]]; then
    printf '/data/wwwroot'
  else
    printf '%s' "${value}"
  fi
}
validate_path() {
  local value="$1" label="$2"
  [[ "${value}" == /* && "$(realpath -m -- "${value}")" == "${value}" ]] || die "${label} must be a normalized absolute path."
  [[ "${value}" =~ ^/[A-Za-z0-9._@%+=:,~-]+(/[A-Za-z0-9._@%+=:,~-]+)*$ ]] || die "${label} contains unsupported path characters."
  case "${value}" in /|/usr|/usr/local|/etc|/var|/data|/home|/root) die "${label} is too broad: ${value}" ;; esac
}
validate_inputs() {
  case "${software_version}" in
    1.27.1.2) source_sha256="74f076f7e364b2a99a6c5f9bb531c27610c78985abe956b442b192a2295f7548" ;;
    1.31.1.1) source_sha256="65b78baadd3f0984055de89bf13f4a1932e5bfe9c31932037a134ea2b1a0ce42" ;;
    1.31.9.1) source_sha256="71d49935bdc186dafc1f4b0a8ba44dba1bf4abc8ca52d4621f2039ec8fdcc95f" ;;
    *) die "Unsupported OpenResty version: ${software_version}; select a Center-published exact release." ;;
  esac
  source_url="https://openresty.org/download/openresty-${software_version}.tar.gz"
  source_signature_url="${source_url}.asc"
  source_archive="openresty-${software_version}.tar.gz"
  [[ "${install_mode}" == "center" || "${install_mode}" == "offline" ]] || die "ONEINSTACK_INSTALL_MODE must be center or offline."
  if [[ "${install_mode}" == "offline" ]]; then
    [[ -n "${offline_package_path}" && "${offline_package_path}" == /* &&
      "$(realpath -m -- "${offline_package_path}")" == "${offline_package_path}" ]] ||
      die "Offline installation requires a normalized absolute Bundle path."
  elif [[ -n "${offline_package_path}" ]]; then
    die "Offline Bundle path cannot be used in Center mode."
  fi
  [[ "${openresty_port}" =~ ^[0-9]+$ && "${openresty_port}" -ge 1 && "${openresty_port}" -le 65535 ]] || die "OPENRESTY_PORT must be a valid TCP port."
  validate_identifier "${run_user}"; validate_identifier "${run_group}"
  validate_path "${install_dir}" INSTALL_DIR; validate_path "${web_root}" WEB_ROOT
  validate_path "${log_dir}" LOG_DIR; validate_path "${php_fpm_socket}" PHP_FPM_SOCKET
  validate_path "${web_vhost_root}" WEB_VHOST_ROOT
  validate_path "${state_root}" ONEINSTACK_COMPONENT_STATE
  validate_path "${web_server_migration_root}" ONEINSTACK_WEB_SERVER_MIGRATION_ROOT
}
managed_openresty_version() {
  if [[ -r "${state_dir}/version" ]]; then
    head -n1 "${state_dir}/version"
    return 0
  fi
  if [[ -r "${state_dir}/installed.json" ]]; then
    sed -nE 's/.*"softwareVersion":"([^"]+)".*/\1/p' "${state_dir}/installed.json" | head -n1
    return 0
  fi
  return 1
}
managed_openresty_state_exists() {
  [[ -r "${state_dir}/version" || -r "${state_dir}/installed.json" ]]
}
managed_openresty_owns_configured_port() {
  managed_openresty_state_exists && openresty_is_running || return 1
  local configured_port
  configured_port="$(configured_default_site_port "${install_dir}/nginx/conf/conf.d/default.conf" || true)"
  [[ -n "${configured_port}" && "${configured_port}" == "${openresty_port}" ]]
}
validate_upgrade_path() {
  local installed_install_dir=""
  if [[ -r "${install_parameters_file}" ]]; then
    installed_install_dir="$(sed -n 's/^INSTALL_DIR=//p' "${install_parameters_file}" | head -n1)"
  fi
  [[ -z "${installed_install_dir}" || "${installed_install_dir}" == "${install_dir}" ]] || die "INSTALL_DIR cannot be migrated in place: ${installed_install_dir} -> ${install_dir}."
  validate_openresty_security_installation
}

ensure_install_port_available() {
  require_command ss
  local listener listener_owner
  listener="$(ss -H -ltnp "sport = :${openresty_port}" 2>/dev/null || true)"
  [[ -n "${listener}" ]] || return 0
  if managed_openresty_owns_configured_port; then
    return 0
  fi
  listener_owner="$(printf '%s\n' "${listener}" | sed -nE 's/.*users:\(\("([^"]+)".*/\1/p' | head -n1)"
  [[ -n "${listener_owner}" ]] || listener_owner="another process"
  die "Port ${openresty_port} is already occupied by ${listener_owner}; choose a free port."
}
persist_install_parameters() {
  install -d -m 0750 -- "${state_dir}"
  local temporary
  temporary="$(mktemp "${state_dir}/.install-parameters.XXXXXX")"
  {
    printf 'OPENRESTY_PORT=%s\n' "${openresty_port}"
    printf 'INSTALL_DIR=%s\n' "${install_dir}"
    printf 'WEB_ROOT=%s\n' "${web_root}"
    printf 'LOG_DIR=%s\n' "${log_dir}"
    printf 'WEB_VHOST_ROOT=%s\n' "${web_vhost_root}"
    printf 'RUN_USER=%s\n' "${run_user}"
    printf 'RUN_GROUP=%s\n' "${run_group}"
    printf 'PHP_FPM_SOCKET=%s\n' "${php_fpm_socket}"
  } >"${temporary}"
  chmod 0600 "${temporary}"
  mv -f -- "${temporary}" "${install_parameters_file}"
}
load_install_parameters() {
  [[ -r "${install_parameters_file}" ]] || return 0
  local requested_openresty_port="${openresty_port}" requested_install_dir="${install_dir}"
  local requested_web_root="${web_root}" requested_log_dir="${log_dir}"
  local requested_web_vhost_root="${web_vhost_root}" requested_run_user="${run_user}" requested_run_group="${run_group}"
  local requested_php_fpm_socket="${php_fpm_socket}"
  local key value
  while IFS='=' read -r key value; do
    case "${key}" in
      OPENRESTY_PORT) openresty_port="${value}" ;;
      INSTALL_DIR) install_dir="${value}" ;;
      WEB_ROOT) web_root="${value}" ;;
      LOG_DIR) log_dir="${value}" ;;
      WEB_VHOST_ROOT) web_vhost_root="${value}" ;;
      RUN_USER) run_user="${value}" ;;
      RUN_GROUP) run_group="${value}" ;;
      PHP_FPM_SOCKET) php_fpm_socket="${value}" ;;
    esac
  done <"${install_parameters_file}"
  local marker
  for key in OPENRESTY_PORT INSTALL_DIR WEB_ROOT LOG_DIR WEB_VHOST_ROOT RUN_USER RUN_GROUP PHP_FPM_SOCKET; do
    marker="ONEINSTACK_PARAMETER_${key}_EXPLICIT"
    [[ "${!marker:-false}" == "true" ]] || continue
    case "${key}" in
      OPENRESTY_PORT) openresty_port="${requested_openresty_port}" ;;
      INSTALL_DIR) install_dir="${requested_install_dir}" ;;
      WEB_ROOT) web_root="${requested_web_root}" ;;
      LOG_DIR) log_dir="${requested_log_dir}" ;;
      WEB_VHOST_ROOT) web_vhost_root="${requested_web_vhost_root}" ;;
      RUN_USER) run_user="${requested_run_user}" ;;
      RUN_GROUP) run_group="${requested_run_group}" ;;
      PHP_FPM_SOCKET) php_fpm_socket="${requested_php_fpm_socket}" ;;
    esac
  done
  web_root="$(normalize_web_root_parameter "${web_root}")"
  openresty_binary="${install_dir}/nginx/sbin/nginx"
  openresty_pid_file="${install_dir}/nginx/logs/nginx.pid"
}
configured_default_site_port() {
  local site_config_file="$1"
  [[ -f "${site_config_file}" ]] || return 0
  sed -nE 's/^[[:space:]]*listen[[:space:]]+([0-9]+)[[:space:]]+default_server.*;/\1/p' \
    "${site_config_file}" | head -n1
}
rewrite_default_site_port() {
  local site_config_file="$1" target_port="$2" candidate
  [[ -f "$site_config_file" ]] || return 0
  candidate="$(mktemp "$(dirname -- "$site_config_file")/.openresty-port.XXXXXX")"
  if ! sed -E "s|^([[:space:]]*listen[[:space:]]+)[0-9]+([[:space:]]+default_server.*;)|\\1$target_port\\2|" "$site_config_file" >"$candidate"; then
    rm -f -- "$candidate"; die 'OpenResty default port transformation failed.'
  fi
  if ! copy_openresty_configuration_file attributes "$site_config_file" "$candidate"; then
    rm -f -- "$candidate"; die 'OPENRESTY_CONFIG_METADATA_UNSUPPORTED: existing site attributes could not be preserved.'
  fi
  mv -f -- "$candidate" "$site_config_file"
}
reconcile_default_site_port() {
  local site_config_file="${install_dir}/nginx/conf/conf.d/default.conf" detected_port
  detected_port="$(configured_default_site_port "${site_config_file}" || true)"
  if [[ "${ONEINSTACK_PARAMETER_OPENRESTY_PORT_EXPLICIT:-false}" == "true" ]]; then
    [[ -z "${detected_port}" || "${detected_port}" == "${openresty_port}" ]] ||
      rewrite_default_site_port "${site_config_file}" "${openresty_port}"
    return 0
  fi
  [[ -z "${detected_port}" ]] || openresty_port="${detected_port}"
}
ensure_openresty_managed_includes() {
  local config_file="${install_dir}/nginx/conf/nginx.conf"
  local add_conf_d=true add_vhost=true candidate
  grep -Eq '^[[:space:]]*include[[:space:]]+([^;[:space:]]*/)?conf\.d/\*\.conf[[:space:]]*;' "${config_file}" && add_conf_d=false
  grep -Fq "include ${web_vhost_root}/*.conf;" "${config_file}" && add_vhost=false
  [[ "${add_conf_d}" == true || "${add_vhost}" == true ]] || return 0
  candidate="$(mktemp "$(dirname -- "${config_file}")/.oneinstack-openresty-includes.XXXXXX")"
  if ! awk -v add_conf_d="${add_conf_d}" -v add_vhost="${add_vhost}" \
    -v conf_d="    include conf.d/*.conf;" -v vhost="    include ${web_vhost_root}/*.conf;" '
      !inserted && $0 ~ /^[[:space:]]*http[[:space:]]*\{/ {
        print
        if (add_conf_d == "true") print conf_d
        if (add_vhost == "true") print vhost
        inserted=1
        next
      }
      { print }
      END { if (!inserted) exit 65 }
    ' "${config_file}" >"${candidate}"; then
    rm -f -- "${candidate}"
    die "OpenResty main configuration does not contain a manageable http block."
  fi
  chmod --reference="${config_file}" "${candidate}"
  chown --reference="${config_file}" "${candidate}"
  copy_openresty_configuration_file attributes "$config_file" "$candidate"
  mv -f -- "${candidate}" "${config_file}"
}
check_host() {
  [[ -r /etc/os-release ]] || die "/etc/os-release is unavailable."
  source /etc/os-release
  os_id="${ID:-}"
  os_release_name="${NAME:-} ${PRETTY_NAME:-}"
  os_version="${VERSION_ID:-}"
  os_major="${os_version%%.*}"
  case "${os_id}" in
    ubuntu)
      case "${os_version}" in 22.04|24.04|26.04) os_family="debian" ;; *) die "Unsupported Ubuntu release: ${os_version}" ;; esac ;;
    debian)
      case "${os_major}" in 11|12|13) os_family="debian" ;; *) die "Unsupported Debian release: ${os_version}" ;; esac ;;
    centos)
      case "${os_major}" in 7|8|9|10) os_family="rhel" ;; *) die "Unsupported CentOS release: ${os_version}" ;; esac
      ;;
    centos-stream)
      case "${os_major}" in 8|9|10) os_family="rhel" ;; *) die "Unsupported CentOS Stream release: ${os_version}" ;; esac
      ;;
    rhel|rocky|almalinux|ol)
      case "${os_major}" in 8|9|10) os_family="rhel" ;; *) die "Unsupported RHEL-family release: ${os_id} ${os_version}" ;; esac ;;
    fedora) os_family="rhel" ;;
    amzn)
      [[ "${os_major}" == "2023" ]] || die "Unsupported Amazon Linux release: ${os_version}"
      os_family="rhel"
      ;;
    sles)
      [[ "${os_major}" == "15" || "${os_major}" == "16" ]] || die "Unsupported SLES release: ${os_version}"
      os_family="suse"
      ;;
    opensuse-leap|opensuse-tumbleweed|opensuse) os_family="suse" ;;
    *) die "Unsupported Linux distribution: ${os_id:-unknown} ${os_version:-unknown}" ;;
  esac
  case "$(uname -m)" in
    x86_64) host_architecture="amd64" ;;
    aarch64|arm64) host_architecture="arm64" ;;
    *) die "Only amd64 and arm64 are supported by this package." ;;
  esac
  case "${os_family}" in
    debian) package_manager="apt" ;;
    rhel) command -v dnf >/dev/null 2>&1 && package_manager="dnf" || package_manager="yum" ;;
    suse) package_manager="zypper" ;;
  esac
}
# APT uses POSIX locks; flock or removing lock files cannot safely replace it.
# Retry only definite lock-contention failures. Network/signature/package errors
# retain their original exit code and are never retried by this helper.
apt_get_with_lock_wait() (
  local output status deadline=$((SECONDS + 120)) remaining delay
  local -a pipeline_status
  output="$(mktemp "${TMPDIR:-/tmp}/oneinstack-openresty-apt.XXXXXX")" || return 1
  trap "$(printf 'rm -f -- %q' "${output}")" EXIT
  trap 'exit 129' HUP
  trap 'exit 130' INT
  trap 'exit 143' TERM
  while :; do
    if LC_ALL=C apt-get "$@" 2>&1 | tee "${output}"; then
      pipeline_status=("${PIPESTATUS[@]}")
    else
      pipeline_status=("${PIPESTATUS[@]}")
    fi
    status="${pipeline_status[0]}"
    ((${pipeline_status[1]} == 0)) || return "${pipeline_status[1]}"
    ((status == 0)) && return 0
    if ((status != 100)) || ! grep -Eq \
      '^E: Could not get lock /var/(lib/apt/lists/lock|cache/apt/archives/lock|lib/dpkg/lock(-frontend)?)(\. It is held by process [0-9]+( |$)| - open \(11: Resource temporarily unavailable\))' "${output}"; then
      return "${status}"
    fi
    if grep '^E:' "${output}" | grep -Ev \
      '^E: (Could not get lock /var/(lib/apt/lists/lock|cache/apt/archives/lock|lib/dpkg/lock(-frontend)?)(\.| )|Unable to (lock directory /var/lib/apt/lists/?|lock the download directory|acquire the dpkg frontend lock|lock the administration directory))' >/dev/null; then
      return "${status}"
    fi
    remaining=$((deadline - SECONDS))
    if ((remaining <= 0)); then
      printf 'ERROR: APT_LOCK_TIMEOUT: package manager lock remained busy for 120 seconds; let the existing APT operation finish before retrying.\n' >&2
      return 100
    fi
    emit_progress 5 apt.lock.waiting "APT is busy; waiting up to ${remaining} more seconds for the existing operation"
    delay=2
    ((remaining < delay)) && delay="${remaining}"
    sleep "${delay}"
  done
)
install_dependencies() {
	if [[ "${install_mode}" == "offline" ]]; then
		install_dependencies_offline
		return
	fi
	case "${os_family}" in
    debian)
      export DEBIAN_FRONTEND=noninteractive
      apt-get update
      apt-get install -y --no-install-recommends \
        acl build-essential patch ca-certificates curl gnupg iproute2 libpcre2-dev libreadline-dev libssl-dev perl tar zlib1g-dev
      ;;
    rhel)
      local package_manager="dnf"
      command -v "${package_manager}" >/dev/null 2>&1 || package_manager="yum"
      local pcre_devel="pcre2-devel"
      local openssl_devel="openssl-devel"
      if [[ "${os_id}" == "centos" && "${os_major}" == "7" ]]; then
        pcre_devel="pcre-devel"
        openssl_devel="openssl11-devel"
      fi
      local packages=(acl gcc gcc-c++ make patch ca-certificates gnupg2 iproute "${pcre_devel}" readline-devel "${openssl_devel}" perl tar gzip zlib-devel)
      command -v curl >/dev/null 2>&1 || packages+=(curl)
      "${package_manager}" install -y "${packages[@]}"
      ;;
    suse)
      zypper --non-interactive refresh
      zypper --non-interactive install --no-recommends \
        acl gcc gcc-c++ make patch ca-certificates curl gpg2 iproute2 libpcre2-devel readline-devel libopenssl-devel perl tar gzip zlib-devel
      ;;
	  esac
}
offline_package_dir() {
	[[ -n "${offline_package_path}" ]] || die "Offline installation requires ONEINSTACK_OFFLINE_PACKAGE_PATH."
	printf '%s/packages/%s/%s/%s\n' "${offline_package_path}" "${os_id}" "${os_version}" "${host_architecture}"
}
validate_offline_bundle() {
  local package_dir
  [[ -d "${offline_package_path}" ]] || die "Offline OpenResty Bundle is unavailable."
  [[ -f "${offline_package_path}/manifest.yaml" ]] || die "Offline Bundle manifest is missing."
  [[ -f "${offline_package_path}/files.sha256" ]] || die "Offline Bundle checksum file is missing."
  [[ -f "${offline_package_path}/bundle-info" ]] || die "Offline Bundle metadata is missing."
  [[ "${ONEINSTACK_OFFLINE_BUNDLE_ID:-}" =~ ^sha256:[0-9a-f]{64}$ && "${ONEINSTACK_OFFLINE_BUNDLE_DIGEST:-}" =~ ^[0-9a-f]{64}$ && "${ONEINSTACK_OFFLINE_BUNDLE_ID}" == "sha256:${ONEINSTACK_OFFLINE_BUNDLE_DIGEST}" ]] || die "OFFLINE_BUNDLE_IDENTITY_MISMATCH: expected the verified Panel-owned Bundle ID and digest."
  if [[ "${package_manager}" == dnf || "${package_manager}" == yum ]]; then
    [[ -f "$(offline_package_dir)/repodata/repomd.xml" ]] || die "OFFLINE_DEPENDENCY_MISSING: rebuild the OpenResty Bundle with native RPM repository metadata."
  fi
  grep -Fxq "component=openresty" "${offline_package_path}/bundle-info" || die "Offline Bundle component metadata is not OpenResty."
  grep -Fxq "packageVersion=${package_version}" "${offline_package_path}/bundle-info" || die "Offline Bundle package version metadata does not match OpenResty ${package_version}."
  grep -Fxq "softwareVersion=${software_version}" "${offline_package_path}/bundle-info" || die "Offline Bundle software version metadata does not match OpenResty ${software_version}."
  grep -Fxq "osId=${os_id}" "${offline_package_path}/bundle-info" || die "Offline Bundle OS metadata does not match this host."
  grep -Fxq "osVersion=${os_version}" "${offline_package_path}/bundle-info" || die "Offline Bundle OS version metadata does not match this host."
  grep -Fxq "architecture=${host_architecture}" "${offline_package_path}/bundle-info" || die "Offline Bundle architecture metadata does not match this host."
  package_dir="$(offline_package_dir)"
  [[ -d "${package_dir}" ]] || die "Offline OpenResty dependencies are missing for this host."
  [[ -f "${offline_package_path}/artifacts/${host_architecture}/${source_archive}" ]] || die "Offline OpenResty source artifact is missing."
  [[ -f "${offline_package_path}/artifacts/${host_architecture}/${source_archive}.asc" ]] || die "Offline OpenResty source signature is missing."
  [[ -f "${offline_package_path}/keys/openresty/release.key" ]] || die "Offline OpenResty signing key is missing."
  for required_script in precheck.sh install.sh configure.sh verify.sh status.sh start.sh stop.sh restart.sh reload.sh rollback.sh uninstall.sh config.sh; do
    [[ -x "${offline_package_path}/scripts/${required_script}" ]] || die "Offline OpenResty lifecycle script is missing: ${required_script}"
  done
  find "${package_dir}" -maxdepth 1 -type f \( -name '*.deb' -o -name '*.rpm' \) -print -quit | grep -q . || die "Offline OpenResty dependency packages are missing."
  (cd "${offline_package_path}" && sha256sum -c files.sha256 --status) || die "Offline Bundle checksum verification failed."
  grep -Eq '^[[:space:]]+id:[[:space:]]+openresty[[:space:]]*$' "${offline_package_path}/manifest.yaml" || die "Offline Bundle component is not OpenResty."
  grep -Eq "^[[:space:]]+version:[[:space:]]+${package_version//./\\.}[[:space:]]*$" "${offline_package_path}/manifest.yaml" || die "Offline Bundle package version does not match OpenResty ${package_version}."
}
install_dependencies_offline() {
  local package_dir
  local -a packages=()
  package_dir="$(offline_package_dir)"
  case "${package_manager}" in
    apt) install_apt_runtime_dependencies "${package_dir}" ;;
    dnf|yum) install_rpm_runtime_dependencies "${package_dir}" ;;
    zypper)
      mapfile -t packages < <(find "${package_dir}" -maxdepth 1 -type f -name '*.rpm' -print | sort)
      ((${#packages[@]} > 0)) || die "OFFLINE_DEPENDENCY_MISSING: no native SUSE RPM files."
      zypper --non-interactive --no-refresh --no-gpg-checks install --allow-unsigned-rpm "${packages[@]}" ;;
  esac
}
ensure_account() {
  getent group "${run_group}" >/dev/null || groupadd --system "${run_group}"
  id "${run_user}" >/dev/null 2>&1 || useradd --system --gid "${run_group}" --home-dir /nonexistent --shell /usr/sbin/nologin "${run_user}"
}
runtime_access_as() {
  local access_user="$1" access_mode="$2" access_path="$3" access_group="${4:-}"
  local -a identity=(-u "${access_user}")
  case "${access_mode}" in -r|-w|-x) ;; *) die "Unsupported runtime access check: ${access_mode}." ;; esac
  [[ -z "${access_group}" ]] || identity+=(-g "${access_group}")
  require_command runuser
  # Some external test implementations only inspect mode bits and miss POSIX
  # ACLs/supplementary groups. Bash's builtin checks effective access on Linux.
  # Keep paths as arguments and suppress startup files/exported shell functions.
  runuser "${identity[@]}" -- /bin/bash --noprofile --norc -p -c \
    'builtin test "$1" "$2"' -- "${access_mode}" "${access_path}"
}
preflight_runtime_parent_chain() {
  local path="$1" current acl entry mask index
  local -a chain=()
  current="${path%/}"
  while [[ "${current}" != / ]]; do
    chain+=("${current}")
    current="$(dirname -- "${current}")"
  done
  for ((index=${#chain[@]}; index > 0; index--)); do
    current="${chain[index - 1]}"
    [[ -e "${current}" ]] || continue
    [[ -d "${current}" && ! -L "${current}" ]] || die "Runtime path contains a non-directory or symbolic link: ${current}."
    if id "${run_user}" >/dev/null 2>&1 && runtime_access_as "${run_user}" -x "${current}"; then continue; fi
    # ACL tools are installed by the install action. Keep checking path types
    # here and repeat the full ACL preflight after dependencies are ready.
    if ! command -v getfacl >/dev/null 2>&1 || ! command -v setfacl >/dev/null 2>&1; then
      continue
    fi
    acl="$(getfacl -cp -- "${current}")" || die "Cannot inspect runtime path ACL on ${current}."
    entry="$(awk -F: -v user="${run_user}" '$1 == "user" && $2 == user {print $3; exit}' <<<"${acl}")"
    [[ -z "${entry}" || "${entry}" == *x* ]] || die "Existing ${run_user} ACL blocks traversal of ${current}; preserving it."
    mask="$(awk -F: '$1 == "mask" && $2 == "" {print $3; exit}' <<<"${acl}")"
    [[ -z "${mask}" || "${mask}" == *x* ]] || die "Existing ACL mask blocks traversal of ${current}; preserving it."
  done
}
preflight_runtime_paths() {
  preflight_runtime_parent_chain "${web_root}/default"
  preflight_runtime_parent_chain "${log_dir}"
}
prepare_runtime_directory() {
  local path="$1" mode="$2"
  if [[ -e "${path}" ]]; then
    [[ -d "${path}" && ! -L "${path}" ]] || die "Runtime path is not a real directory: ${path}."
    return 0
  fi
  install -d -m "${mode}" -- "${path}"
  chown "${run_user}:${run_group}" -- "${path}"
}
record_managed_path_acl() {
  local acl_user="$1" acl_path="$2" permissions="${3:---x}" prior_acl="${4:-}" applied_acl_hash="${5:-}" record
  record="${acl_user}"$'\t'"${acl_path}"$'\t'"${permissions}"
  if [[ -n "${prior_acl}" && -n "${applied_acl_hash}" ]]; then
    record+=$'\t'"${prior_acl}"$'\t'"${applied_acl_hash}"
  fi
  install -d -m 0750 -- "${state_dir}"
  if [[ ! -f "${managed_path_acl_file}" ]] || ! grep -Fqx -- "${record}" "${managed_path_acl_file}"; then
    printf '%s\n' "${record}" >>"${managed_path_acl_file}"
    chmod 0600 "${managed_path_acl_file}"
  fi
  if [[ -n "${path_acl_transaction_file}" && -f "${path_acl_transaction_file}" ]] &&
    ! grep -Fqx -- "${record}" "${path_acl_transaction_file}"; then
    printf '%s\n' "${record}" >>"${path_acl_transaction_file}"
    chmod 0600 "${path_acl_transaction_file}"
  fi
  if [[ -f "${transaction_path_acl_file}" ]] &&
    ! grep -Fqx -- "${record}" "${transaction_path_acl_file}"; then
    printf '%s\n' "${record}" >>"${transaction_path_acl_file}"
    chmod 0600 "${transaction_path_acl_file}"
  fi
}
ensure_runtime_path_traversal() {
  local acl_user="$1" managed_path="$2" description="$3"
  local current_path index current_acl access_mask existing_line effective_permissions
  local applied_acl applied_entry applied_mask path_mode filesystem_type
  local -a path_chain=()
  current_path="${managed_path%/}"
  while [[ "${current_path}" != "/" ]]; do
    path_chain+=("${current_path}")
    current_path="$(dirname -- "${current_path}")"
  done
  for ((index=${#path_chain[@]}; index > 0; index--)); do
    current_path="${path_chain[index - 1]}"
    [[ -d "${current_path}" && ! -L "${current_path}" ]] ||
      die "${description} contains a missing or symbolic-link directory: ${current_path}."
    if runtime_access_as "${acl_user}" -x "${current_path}"; then
      continue
    fi
    require_command getfacl
    require_command setfacl
    current_acl="$(getfacl -cp -- "${current_path}")" ||
      die "Unable to inspect the ACL for ${current_path}."
    existing_line="$(awk -F: -v user="${acl_user}" '$1 == "user" && $2 == user {print; exit}' <<<"${current_acl}")"
    if [[ -n "${existing_line}" ]]; then
      effective_permissions="$(awk -F'#effective:' '{print $2}' <<<"${existing_line}" | tr -d '[:space:]')"
      [[ -n "${effective_permissions}" ]] || effective_permissions="$(awk -F: '{print $3}' <<<"${existing_line}" | tr -d '[:space:]')"
      [[ "${effective_permissions}" == *x* ]] ||
        die "Existing ACL entry for ${acl_user} on ${current_path} does not permit traversal and was preserved."
      die "${acl_user} still cannot traverse ${current_path} despite its existing ACL entry; refusing to overwrite it."
    fi
    access_mask="$(awk -F: '$1 == "mask" && $2 == "" {print $3; exit}' <<<"${current_acl}")"
    if [[ -n "${access_mask}" ]]; then
      [[ "${access_mask}" == *x* ]] ||
        die "Existing ACL mask on ${current_path} denies traversal; refusing to broaden unrelated ACL access."
      setfacl --no-mask -m "u:${acl_user}:--x" -- "${current_path}" ||
        die "Unable to grant ${acl_user} traverse access to ${current_path}."
    else
      setfacl -m "u:${acl_user}:--x" -- "${current_path}" ||
        die "Unable to grant ${acl_user} traverse access to ${current_path}."
    fi
    record_managed_path_acl "${acl_user}" "${current_path}"
    if ! runtime_access_as "${acl_user}" -x "${current_path}"; then
      applied_acl="$(getfacl -cp -- "${current_path}" 2>/dev/null || true)"
      applied_entry="$(awk -F: -v user="${acl_user}" '$1 == "user" && $2 == user {print $3; exit}' <<<"${applied_acl}")"
      applied_mask="$(awk -F: '$1 == "mask" && $2 == "" {print $3; exit}' <<<"${applied_acl}")"
      path_mode="$(stat -c '%a %u:%g' -- "${current_path}" 2>/dev/null || true)"
      filesystem_type="$(stat -f -c '%T' -- "${current_path}" 2>/dev/null || true)"
      die "ACL_TRAVERSAL_DENIED: ${acl_user} still cannot traverse ${current_path} after applying the managed ACL (entry=${applied_entry:-missing}, mask=${applied_mask:-none}, mode_owner=${path_mode:-unavailable}, filesystem=${filesystem_type:-unavailable}); inspect filesystem and security policy."
    fi
  done
}
ensure_runtime_file_read() {
  local acl_user="$1" managed_file="$2" description="$3"
  local current_acl access_mask existing_line effective_permissions
  [[ -f "${managed_file}" && ! -L "${managed_file}" ]] ||
    die "${description} is not a regular file: ${managed_file}."
  if runtime_access_as "${acl_user}" -r "${managed_file}"; then
    return 0
  fi
  require_command getfacl
  require_command setfacl
  current_acl="$(getfacl -cp -- "${managed_file}")" ||
    die "Unable to inspect the ACL for ${managed_file}."
  existing_line="$(awk -F: -v user="${acl_user}" '$1 == "user" && $2 == user {print; exit}' <<<"${current_acl}")"
  if [[ -n "${existing_line}" ]]; then
    effective_permissions="$(awk -F'#effective:' '{print $2}' <<<"${existing_line}" | tr -d '[:space:]')"
    [[ -n "${effective_permissions}" ]] || effective_permissions="$(awk -F: '{print $3}' <<<"${existing_line}" | tr -d '[:space:]')"
    [[ "${effective_permissions}" == *r* ]] ||
      die "Existing ACL entry for ${acl_user} on ${managed_file} does not permit reading and was preserved."
    die "${acl_user} still cannot read ${managed_file} despite its existing ACL entry; refusing to overwrite it."
  fi
  access_mask="$(awk -F: '$1 == "mask" && $2 == "" {print $3; exit}' <<<"${current_acl}")"
  if [[ -n "${access_mask}" ]]; then
    [[ "${access_mask}" == *r* ]] ||
      die "Existing ACL mask on ${managed_file} denies reading; refusing to broaden unrelated ACL access."
    setfacl --no-mask -m "u:${acl_user}:r--" -- "${managed_file}" ||
      die "Unable to grant ${acl_user} read access to ${managed_file}."
  else
    setfacl -m "u:${acl_user}:r--" -- "${managed_file}" ||
      die "Unable to grant ${acl_user} read access to ${managed_file}."
  fi
  record_managed_path_acl "${acl_user}" "${managed_file}" "r--"
  runtime_access_as "${acl_user}" -r "${managed_file}" ||
    die "${acl_user} still cannot read ${managed_file} after applying the managed ACL."
}
ensure_runtime_directory_write() {
  local acl_user="$1" managed_dir="$2" description="$3"
  local current_acl access_mask existing_line effective_permissions prior_acl applied_acl_hash
  [[ -d "${managed_dir}" && ! -L "${managed_dir}" ]] ||
    die "${description} is not a real directory: ${managed_dir}."
  if runtime_access_as "${acl_user}" -w "${managed_dir}" &&
    runtime_access_as "${acl_user}" -x "${managed_dir}"; then
    return 0
  fi
  require_command getfacl
  require_command setfacl
  current_acl="$(getfacl -cp -- "${managed_dir}")" ||
    die "Unable to inspect the ACL for ${managed_dir}."
  existing_line="$(awk -F: -v user="${acl_user}" '$1 == "user" && $2 == user {print; exit}' <<<"${current_acl}")"
  if [[ -n "${existing_line}" ]]; then
    effective_permissions="$(awk -F'#effective:' '{print $2}' <<<"${existing_line}" | tr -d '[:space:]')"
    [[ -n "${effective_permissions}" ]] || effective_permissions="$(awk -F: '{print $3}' <<<"${existing_line}" | tr -d '[:space:]')"
    [[ "${effective_permissions}" == *w* && "${effective_permissions}" == *x* ]] ||
      die "Existing ACL entry for ${acl_user} on ${managed_dir} does not permit writing and traversal and was preserved."
    die "${acl_user} still cannot write ${managed_dir} despite its existing ACL entry; refusing to overwrite it."
  fi
  access_mask="$(awk -F: '$1 == "mask" && $2 == "" {print $3; exit}' <<<"${current_acl}")"
  if [[ -n "${access_mask}" ]]; then
    if awk -F: -v mask="${access_mask}" '
      ($1 == "group" || ($1 == "user" && $2 != "")) {
        if ((index(mask, "w") == 0 && index($3, "w") > 0) ||
            (index(mask, "x") == 0 && index($3, "x") > 0)) widens = 1
      }
      END {exit widens ? 0 : 1}
    ' <<<"${current_acl}"; then
      die "Expanding the ACL mask on ${managed_dir} would grant additional access to existing entries; refusing to change it."
    fi
  fi
  [[ -f "${transaction_path_acl_file}" || -f "${path_acl_transaction_file:-}" ]] ||
    die "RUNTIME_TRANSACTION_MISSING: directory access requires an active component transaction."
  prior_acl="$(printf '%s\n' "${current_acl}" | base64 -w 0)"
  setfacl -m "u:${acl_user}:-wx" -- "${managed_dir}" ||
    die "Unable to grant ${acl_user} write access to ${managed_dir}."
  applied_acl_hash="$(getfacl -cp -- "${managed_dir}" | sha256sum | awk '{print $1}')" ||
    die "Unable to record the ACL applied to ${managed_dir}."
  record_managed_path_acl "${acl_user}" "${managed_dir}" "-wx" "${prior_acl}" "${applied_acl_hash}"
  runtime_access_as "${acl_user}" -w "${managed_dir}" &&
    runtime_access_as "${acl_user}" -x "${managed_dir}" ||
    die "${acl_user} still cannot write ${managed_dir} after applying the managed ACL."
}
normalize_runtime_permissions() {
  ensure_account
  prepare_runtime_directory "${web_root}" 0755
  prepare_runtime_directory "${web_root}/default" 0755
  prepare_runtime_directory "${log_dir}" 0750
  chmod 0755 "${install_dir}" "${install_dir}/nginx/sbin" "${openresty_binary}"
  ensure_runtime_path_traversal "${run_user}" "${web_root}" "WEB_ROOT"
  ensure_runtime_path_traversal "${run_user}" "$(dirname -- "${log_dir}")" "LOG_DIR"
  ensure_runtime_directory_write "${run_user}" "${log_dir}" "LOG_DIR"
  emit_progress 20 permissions.runtime.applied "OpenResty web and log directory permissions applied"
}
verify_runtime_permissions() {
  require_command runuser
  runtime_access_as "${run_user}" -x "${web_root}" ||
    die "OpenResty worker user cannot traverse the managed web root."
  runtime_access_as "${run_user}" -x "${web_root}/default" ||
    die "OpenResty worker user cannot traverse the default web root."
  runtime_access_as "${run_user}" -r "${web_root}/default" ||
    die "OpenResty worker user cannot read the default web root."
  if [[ -e "${web_root}/default/index.html" || -L "${web_root}/default/index.html" ]]; then
    [[ -f "${web_root}/default/index.html" && ! -L "${web_root}/default/index.html" ]] ||
      die "OpenResty default index is not a regular file."
    runtime_access_as "${run_user}" -r "${web_root}/default/index.html" ||
      die "OpenResty worker user cannot read the default index."
  fi
  runtime_access_as "${run_user}" -w "${log_dir}" ||
    die "OpenResty worker user cannot write the managed log directory."
  emit_progress 25 permissions.runtime.verified "OpenResty runtime access verified as ${run_user}"
}
php_socket_group_name() {
  stat -c '%G' -- "${php_fpm_socket}"
}
managed_php_socket_uses_shared_group() {
  local runtime_file="${state_root}/php/runtime-params" php_install_dir pool_file
  [[ -f "${runtime_file}" ]] || return 1
  grep -Fxq -- "socket-path=${php_fpm_socket}" "${runtime_file}" || return 1
  php_install_dir="$(sed -n 's/^install-dir=//p' "${runtime_file}" | head -n1)"
  [[ "${php_install_dir}" == /* ]] || return 1
  pool_file="${php_install_dir}/etc/php-fpm.d/99-oneinstack.conf"
  [[ -f "${pool_file}" && ! -L "${pool_file}" ]] || return 1
  grep -Eq "^[[:space:]]*listen\\.group[[:space:]]*=[[:space:]]*${php_socket_access_group}[[:space:]]*$" "${pool_file}"
}
worker_can_access_php_socket() {
  local worker_user="$1" worker_group="$2"
  require_command runuser
  runuser -u "${worker_user}" -g "${worker_group}" -- true ||
    die "Cannot check PHP-FPM socket access as OpenResty worker ${worker_user}:${worker_group}."
  runtime_access_as "${worker_user}" -w "${php_fpm_socket}" "${worker_group}"
}
check_php_socket_access() {
  local worker_user="$1" worker_group="$2" allow_managed_group="${3:-false}"
  [[ -S "${php_fpm_socket}" ]] || return 0
  if worker_can_access_php_socket "${worker_user}" "${worker_group}"; then
    return 0
  fi
  if [[ "${allow_managed_group}" == "true" && "$(php_socket_group_name)" == "${php_socket_access_group}" ]] &&
    managed_php_socket_uses_shared_group; then
    return 0
  fi
  die "PHP-FPM socket ${php_fpm_socket} denies OpenResty worker ${worker_user}:${worker_group}; configure PHP-FPM socketGroup for this worker group, or use the dedicated ${php_socket_access_group} group."
}
precheck_php_socket_access() {
  local socket_owner socket_group socket_mode
  [[ -S "${php_fpm_socket}" ]] || return 0
  if command -v runuser >/dev/null 2>&1 &&
    id "${run_user}" >/dev/null 2>&1 && getent group "${run_group}" >/dev/null; then
    check_php_socket_access "${run_user}" "${run_group}" true
    return 0
  fi
  require_command stat
  read -r socket_owner socket_group socket_mode < <(stat -c '%U %G %a' -- "${php_fpm_socket}")
  if (( (8#${socket_mode} & 2) != 0 )); then return 0; fi
  if [[ "${socket_owner}" == "${run_user}" ]] && (( (8#${socket_mode} & 0200) != 0 )); then return 0; fi
  if [[ "${socket_group}" == "${run_group}" ]] && (( (8#${socket_mode} & 0020) != 0 )); then return 0; fi
  if [[ "${socket_group}" == "${php_socket_access_group}" ]] &&
    (( (8#${socket_mode} & 0020) != 0 )) && managed_php_socket_uses_shared_group; then return 0; fi
  die "PHP-FPM socket ${php_fpm_socket} is ${socket_owner}:${socket_group} mode ${socket_mode}; new OpenResty worker ${run_user}:${run_group} will not be able to connect. Configure PHP-FPM socketGroup for ${run_group}, or use the managed ${php_socket_access_group} group before installing OpenResty."
}
ensure_php_socket_access() {
  local worker_user="$1" worker_group="$2" before_line after_line before_hash after_hash record
  [[ -S "${php_fpm_socket}" ]] || return 0
  if worker_can_access_php_socket "${worker_user}" "${worker_group}"; then
    return 0
  fi
  [[ "$(php_socket_group_name)" == "${php_socket_access_group}" ]] &&
    managed_php_socket_uses_shared_group ||
    check_php_socket_access "${worker_user}" "${worker_group}"
  require_command usermod
  before_line="$(grep -E "^${php_socket_access_group}:" /etc/group | head -n1 || true)"
  [[ -n "${before_line}" ]] || die "The dedicated PHP-FPM socket group is not a local group."
  if id -nG "${worker_user}" | tr ' ' '\n' | grep -Fxq "${php_socket_access_group}"; then
    die "OpenResty worker ${worker_user} already belongs to ${php_socket_access_group}, but cannot access ${php_fpm_socket}."
  fi
  before_hash="$(printf '%s\n' "${before_line}" | sha256sum | awk '{print $1}')"
  usermod -aG "${php_socket_access_group}" "${worker_user}" ||
    die "Unable to add OpenResty worker ${worker_user} to ${php_socket_access_group}."
  after_line="$(grep -E "^${php_socket_access_group}:" /etc/group | head -n1 || true)"
  [[ -n "${after_line}" ]] || {
    gpasswd -d "${worker_user}" "${php_socket_access_group}" >/dev/null || true
    die "The dedicated PHP-FPM socket group disappeared after adding ${worker_user}."
  }
  after_hash="$(printf '%s\n' "${after_line}" | sha256sum | awk '{print $1}')"
  record="${worker_user}"$'\t'"${before_hash}"$'\t'"${after_hash}"
  if ! printf '%s\n' "${record}" >>"${transaction_php_socket_members_file}"; then
    gpasswd -d "${worker_user}" "${php_socket_access_group}" >/dev/null || true
    die "Unable to record the PHP-FPM socket group change."
  fi
  printf '%s\n' "${record}" >>"${managed_php_socket_members_file}"
  chmod 0600 "${managed_php_socket_members_file}" "${transaction_php_socket_members_file}"
  worker_can_access_php_socket "${worker_user}" "${worker_group}" ||
    die "OpenResty worker ${worker_user} cannot access ${php_fpm_socket} after joining ${php_socket_access_group}."
}
remove_managed_php_socket_members() {
  local records_file="$1" index member before_hash after_hash current_line current_hash
  local -a records=()
  [[ -f "${records_file}" ]] || return 0
  mapfile -t records <"${records_file}"
  for ((index=${#records[@]}-1; index>=0; index--)); do
    IFS=$'\t' read -r member before_hash after_hash <<<"${records[index]}"
    [[ "${member}" =~ ^[a-z_][a-z0-9_-]{0,30}$ && "${before_hash}" =~ ^[0-9a-f]{64}$ && "${after_hash}" =~ ^[0-9a-f]{64}$ ]] || continue
    current_line="$(grep -E "^${php_socket_access_group}:" /etc/group | head -n1 || true)"
    [[ -n "${current_line}" ]] || continue
    current_hash="$(printf '%s\n' "${current_line}" | sha256sum | awk '{print $1}')"
    if [[ "${current_hash}" == "${after_hash}" ]]; then
      gpasswd -d "${member}" "${php_socket_access_group}" >/dev/null ||
        printf 'WARNING: OpenResty-managed PHP socket group membership for %s could not be removed.\n' "${member}" >&2
    else
      printf 'WARNING: PHP socket group membership changed externally; preserving %s.\n' "${member}" >&2
    fi
  done
}
remove_managed_path_acl_entries() {
  local records_file="$1" acl_user acl_path expected_permissions current_permissions prior_acl applied_acl_hash current_acl_hash acl_backup
  [[ -f "${records_file}" ]] || return 0
  if ! command -v getfacl >/dev/null 2>&1 || ! command -v setfacl >/dev/null 2>&1; then
    printf 'WARNING: managed OpenResty path ACL could not be restored because ACL utilities are unavailable.\n' >&2
    return 0
  fi
  while IFS=$'\t' read -r acl_user acl_path expected_permissions prior_acl applied_acl_hash; do
    [[ "${acl_user}" =~ ^[a-z_][a-z0-9_-]{0,30}$ && "${acl_path}" == /* && "${acl_path}" != "/" && ! -L "${acl_path}" && ( -d "${acl_path}" || -f "${acl_path}" ) ]] || continue
    expected_permissions="${expected_permissions:---x}"
    current_permissions="$(getfacl -cp -- "${acl_path}" 2>/dev/null | awk -F: -v user="${acl_user}" '$1 == "user" && $2 == user {print $3; exit}' || true)"
    if [[ "${current_permissions}" == "${expected_permissions}" ]]; then
      if [[ -n "${prior_acl}" && "${applied_acl_hash}" =~ ^[0-9a-f]{64}$ ]]; then
        current_acl_hash="$(getfacl -cp -- "${acl_path}" | sha256sum | awk '{print $1}' || true)"
        if [[ "${current_acl_hash}" == "${applied_acl_hash}" ]]; then
          acl_backup="$(mktemp "${state_dir}/.openresty-acl-restore.XXXXXX")" || continue
          if printf '%s' "${prior_acl}" | base64 -d >"${acl_backup}" &&
            setfacl --set-file="${acl_backup}" -- "${acl_path}"; then
            rm -f -- "${acl_backup}"
            continue
          fi
          rm -f -- "${acl_backup}"
          printf 'WARNING: managed OpenResty path ACL could not be restored for %s.\n' "${acl_path}" >&2
        else
          setfacl --no-mask -x "u:${acl_user}" -- "${acl_path}" ||
            printf 'WARNING: managed OpenResty ACL entry could not be removed for %s.\n' "${acl_path}" >&2
        fi
      else
        setfacl --no-mask -x "u:${acl_user}" -- "${acl_path}" ||
          printf 'WARNING: managed OpenResty path ACL could not be restored for %s.\n' "${acl_path}" >&2
      fi
    elif [[ -n "${current_permissions}" ]]; then
      printf 'WARNING: managed OpenResty path ACL for %s was changed externally and was preserved.\n' "${acl_path}" >&2
    fi
  done <"${records_file}"
}
restore_transaction_path_acl() {
  local records_file="$1" temporary record
  [[ -f "${records_file}" ]] || return 0
  remove_managed_path_acl_entries "${records_file}"
  if [[ -f "${managed_path_acl_file}" ]]; then
    temporary="$(mktemp "${state_dir}/.managed-path-acl.XXXXXX")"
    while IFS= read -r record; do
      grep -Fqx -- "${record}" "${records_file}" || printf '%s\n' "${record}" >>"${temporary}"
    done <"${managed_path_acl_file}"
    if [[ -s "${temporary}" ]]; then
      chmod 0600 "${temporary}"
      mv -f -- "${temporary}" "${managed_path_acl_file}"
    else
      rm -f -- "${temporary}" "${managed_path_acl_file}"
    fi
  fi
  rm -f -- "${records_file}"
}
download_verified() {
  local destination="$1" signature key_file gpg_home fingerprints verification_status gpg_import_output
  local fingerprint marker status signing_fingerprint created timestamp expire version reserved pubkey hash class primary_fingerprint rest
  local gpg_command="gpg"
  command -v "${gpg_command}" >/dev/null 2>&1 || gpg_command="gpg2"
  require_command "${gpg_command}"
  if [[ "${install_mode}" == "offline" ]]; then
    local offline_source="${offline_package_path}/artifacts/${host_architecture}/${source_archive}"
    cp -- "${offline_source}" "${destination}"
    signature="${destination}.asc"
    cp -- "${offline_source}.asc" "${signature}"
    key_file="${offline_package_path}/keys/openresty/release.key"
  else
    curl --proto '=https' --tlsv1.2 --fail --location --retry 3 --connect-timeout 20 --output "${destination}" "${source_url}"
    signature="${destination}.asc"
    curl --proto '=https' --tlsv1.2 --fail --location --retry 3 --connect-timeout 20 --output "${signature}" "${source_signature_url}"
    key_file="${openresty_release_signing_key_file}"
    [[ -f "${key_file}" ]] || die "Bundled OpenResty release signing key is missing."
  fi
  printf '%s  %s\n' "${source_sha256}" "${destination}" | sha256sum --check --status || die "OpenResty source checksum verification failed."
  gpg_home="$(mktemp -d "$(dirname -- "${destination}")/.gnupg.XXXXXX")"
  chmod 0700 "${gpg_home}"
  if ! gpg_import_output="$("${gpg_command}" --batch --homedir "${gpg_home}" --import "${key_file}" 2>&1)"; then
    if grep -qi "no user ID" <<<"${gpg_import_output}"; then
      die "OpenResty release signing key has no importable user ID for this GnuPG version."
    fi
    die "OpenResty release signing key import failed."
  fi
  fingerprints="$("${gpg_command}" --batch --homedir "${gpg_home}" --with-colons --fingerprint 2>/dev/null | awk -F: '$1 == "fpr" {print $10}')"
  if [[ -z "${fingerprints}" ]] && grep -qi "no user ID" <<<"${gpg_import_output}"; then
    die "OpenResty release signing key has no importable user ID for this GnuPG version."
  fi
  grep -Fxq "${openresty_release_signing_fingerprint}" <<<"${fingerprints}" || die "OpenResty release signing key fingerprint verification failed."
  verification_status="$("${gpg_command}" --batch --homedir "${gpg_home}" --status-fd=1 --verify "${signature}" "${destination}" 2>/dev/null)" || die "OpenResty source signature verification failed."
  local signature_verified=false
  while IFS=' ' read -r marker status signing_fingerprint created timestamp expire version reserved pubkey hash class primary_fingerprint rest; do
    [[ "${marker}" == "[GNUPG:]" && "${status}" == "VALIDSIG" ]] || continue
    if [[ "${signing_fingerprint}" == "${openresty_release_signing_fingerprint}" || "${primary_fingerprint}" == "${openresty_release_signing_fingerprint}" ]]; then
      signature_verified=true
      break
    fi
  done <<<"${verification_status}"
  [[ "${signature_verified}" == true ]] || die "OpenResty source signature fingerprint verification failed."
  rm -rf -- "${gpg_home}"
}
systemd_available() {
  command -v systemctl >/dev/null 2>&1 &&
    systemctl show-environment >/dev/null 2>&1
}
systemctl_property_value() {
  local unit="$1" property="$2" value
  value="$(systemctl show "${unit}" --property="${property}" 2>/dev/null || true)"
  if [[ "${value}" == "${property}="* ]]; then
    value="${value#*=}"
  fi
  printf '%s' "${value}"
}
legacy_openresty_service_matches() {
  systemd_available || return 1
  [[ -x "${openresty_binary}" || -x "${install_dir}/nginx/sbin/nginx" ]] || return 1
  local exec_start="$(systemctl_property_value "${legacy_service_name}.service" ExecStart)"
  [[ "${exec_start}" == *"${openresty_binary}"* || "${exec_start}" == *"${install_dir}/nginx/sbin/nginx"* ]]
}
legacy_openresty_is_active() {
  legacy_openresty_service_matches || return 1
  systemctl is-active --quiet "${legacy_service_name}.service"
}
legacy_openresty_is_enabled() {
  legacy_openresty_service_matches || return 1
  systemctl is-enabled --quiet "${legacy_service_name}.service"
}
adopt_legacy_openresty_enablement() {
  legacy_openresty_service_matches || return 0
  if legacy_openresty_is_enabled; then
    systemctl disable "${legacy_service_name}.service" 2>/dev/null || true
    systemctl enable "${service_name}.service" 2>/dev/null || true
  fi
}
openresty_runtime_binary() {
  [[ -x "${openresty_binary}" ]] && { printf '%s' "${openresty_binary}"; return 0; }
  [[ -x "${install_dir}/nginx/sbin/nginx" ]] && { printf '%s' "${install_dir}/nginx/sbin/nginx"; return 0; }
  return 1
}
openresty_main_config() {
  [[ -f "${install_dir}/nginx/conf/nginx.conf" ]] && { printf '%s' "${install_dir}/nginx/conf/nginx.conf"; return 0; }
  [[ -f "${install_dir}/nginx/conf/nginx.conf" ]] && { printf '%s' "${install_dir}/nginx/conf/nginx.conf"; return 0; }
  return 1
}
openresty_runtime_pid_file() {
  [[ -f "${install_dir}/nginx/logs/nginx.pid" ]] && { printf '%s' "${install_dir}/nginx/logs/nginx.pid"; return 0; }
  printf '%s' "${install_dir}/nginx/logs/nginx.pid"
}
openresty_is_running() {
  if systemd_available; then
    systemctl is-active --quiet "${service_name}.service" && return 0
    legacy_openresty_is_active && return 0
    return 1
  fi
  local pid=""
  runtime_pid_file="$(openresty_runtime_pid_file || true)"
  [[ -r "${runtime_pid_file}" ]] && read -r pid <"${runtime_pid_file}"
  [[ "${pid}" =~ ^[0-9]+$ ]] && kill -0 "${pid}" 2>/dev/null
}
external_openresty_detected() { return 1; }
snapshot_external_openresty() { return 0; }
snapshot_managed_openresty_config() {
  [[ -d "${install_dir}/nginx/conf" ]] || return 0
  local snapshot="${web_server_migration_root}/openresty/$(date -u +%Y%m%dT%H%M%SZ)-$$"
  install -d -m 0700 -- "${snapshot}"
  cp -a -- "${install_dir}/nginx/conf" "${snapshot}/config"
  printf '%s\n' openresty >"${snapshot}/component"
  emit_progress 12 migration.config.snapshot "Preserved OpenResty virtual-host configuration for the next Web server"
}
migrate_external_openresty_config() {
  [[ -d "${external_migration_dir}/config" ]] || return 0
  local source destination index=0
  shopt -s nullglob
  for source in "${external_migration_dir}/config/conf.d/"*.conf \
    "${external_migration_dir}/config/sites-enabled/"*; do
    [[ -f "${source}" && ! -L "${source}" ]] || continue
    if grep -Eq '/etc/openresty|include[[:space:]]+[^;]*\*' "${source}"; then
      die "External OpenResty configuration cannot be migrated safely: $(basename -- "${source}")"
    fi
    index=$((index + 1))
    destination="${install_dir}/nginx/conf/conf.d/migrated-$(printf '%03d' "${index}")-$(basename -- "${source}")"
    install -m 0640 -- "${source}" "${destination}"
    emit_progress 55 migration.config.copied "Migrated OpenResty virtual-host configuration $(basename -- "${source}")"
  done
  shopt -u nullglob
}
commit_external_openresty() {
  return 0
}
start_openresty() {
  if systemd_available; then
    if [[ -x "${openresty_binary}" ]]; then
      systemctl start "${service_name}.service"
    elif legacy_openresty_service_matches; then
      systemctl start "${legacy_service_name}.service"
    else
      systemctl start "${service_name}.service"
    fi
    return
  fi
  local runtime_binary runtime_config
  runtime_binary="$(openresty_runtime_binary)"
  runtime_config="$(openresty_main_config)"
  "${runtime_binary}" -p "${install_dir}/nginx/" -c "${runtime_config}"
}
stop_openresty() {
  if systemd_available; then
    if systemctl is-active --quiet "${service_name}.service"; then
      systemctl stop "${service_name}.service"
    fi
    if legacy_openresty_service_matches && legacy_openresty_is_active; then
      systemctl stop "${legacy_service_name}.service" 2>/dev/null || true
    fi
    local attempt
    for attempt in {1..30}; do
      openresty_is_running || return 0
      sleep 1
    done
    die "OpenResty did not stop within 30 seconds."
    return
  fi
  openresty_is_running || return 0
  local runtime_binary runtime_config
  runtime_binary="$(openresty_runtime_binary)"
  runtime_config="$(openresty_main_config)"
  "${runtime_binary}" -p "${install_dir}/nginx/" -c "${runtime_config}" -s quit
  local attempt
  for attempt in {1..30}; do
    openresty_is_running || return 0
    sleep 1
  done
  die "OpenResty did not stop within 30 seconds."
}
reload_openresty() {
  local reload_status=0
  if systemd_available; then
    if systemctl is-active --quiet "${service_name}.service"; then
      systemctl reload "${service_name}.service" || reload_status=$?
    elif legacy_openresty_service_matches; then
      systemctl reload "${legacy_service_name}.service" || reload_status=$?
    else
      systemctl reload "${service_name}.service" || reload_status=$?
    fi
    # A bare return in an EXIT trap inherits the original failure on Bash 5.
    return "${reload_status}"
  fi
  runtime_binary="$(openresty_runtime_binary)"
  runtime_config="$(openresty_main_config)"
  "${runtime_binary}" -p "${install_dir}/nginx/" -c "${runtime_config}" -s reload
}
prepare_rollback() {
  require_no_openresty_pending_transaction
  require_command perl
  install -d -m 0750 -- "${state_dir}"
  mkdir -m 0750 -- "${rollback_dir}"
  printf '%s\n' "${ONEINSTACK_TASK_ID:-manual}" >"${rollback_dir}/owner"
  chmod 0600 "${rollback_dir}/owner"
  install -d -m 0700 -- "${rollback_dir}/state"
  local name
  for name in install-parameters version installed.json managed-path-acl; do
    [[ ! -e "${state_dir}/${name}" ]] || cp -a -- "${state_dir}/${name}" "${rollback_dir}/state/${name}"
  done
  [[ ! -e "${unit_file}" ]] || cp -a -- "${unit_file}" "${rollback_dir}/openresty.service"
  : >"${transaction_path_acl_file}"
  chmod 0600 "${transaction_path_acl_file}"
  if systemd_available; then
    if systemctl is-enabled --quiet "${service_name}.service" 2>/dev/null; then : >"${rollback_dir}/managed-was-enabled"; fi
    if legacy_openresty_is_enabled; then : >"${rollback_dir}/legacy-was-enabled"; fi
    if systemctl is-active --quiet "${service_name}.service"; then
      printf 'managed\n' >"${rollback_dir}/active-service"
    elif legacy_openresty_is_active; then
      printf 'legacy\n' >"${rollback_dir}/active-service"
    fi
  elif openresty_is_running; then
    printf 'direct\n' >"${rollback_dir}/active-service"
  fi
  : >"${rollback_dir}/metadata-ready"
  if openresty_is_running; then stop_openresty; fi
  ! openresty_is_running || die "SNAPSHOT_SERVICE_ACTIVE: OpenResty must stop before replacing its runtime."
  if [[ -e "${install_dir}" ]]; then
    # Perl rename(2) cannot silently fall back to a partial cross-device copy.
    perl -e 'rename($ARGV[0], $ARGV[1]) or die "atomic runtime snapshot failed: $!\n"' -- "${install_dir}" "${rollback_dir}/install"
  else
    : >"${rollback_dir}/install-absent"
  fi
  : >"${rollback_dir}/install-replace-ready"
  snapshot_external_openresty
}
restore_rollback() {
  validate_openresty_transaction_owner
  local active_service="" name
  [[ -d "${rollback_dir}" ]] || die "No OpenResty rollback point is available."
  if [[ ! -f "${rollback_dir}/metadata-ready" ]]; then
    # Runtime/service mutation occurs only after this barrier.
    rm -rf -- "${rollback_dir}"
    echo "OpenResty recovery metadata was incomplete; the original runtime was not changed."
    return 0
  fi
  require_command perl
  stop_openresty 2>/dev/null || true
  restore_transaction_path_acl "${transaction_path_acl_file}"
  if [[ ! -f "${rollback_dir}/restored" ]]; then
    if [[ -d "${rollback_dir}/install" ]]; then
      if [[ ! -f "${rollback_dir}/install-restore-started" ]]; then
        [[ ! -e "${install_dir}" ]] || rm -rf -- "${install_dir}"
        : >"${rollback_dir}/install-restore-started"
      fi
      [[ ! -e "${install_dir}" ]] || die "RECOVERY_PATH_CONFLICT: preserve the unexpected runtime path before retrying rollback."
      perl -e 'rename($ARGV[0], $ARGV[1]) or die "atomic runtime restore failed: $!\n"' -- "${rollback_dir}/install" "${install_dir}"
    elif [[ -f "${rollback_dir}/install-restore-started" ]]; then
      [[ -d "${install_dir}" ]] || die "RECOVERY_RUNTIME_MISSING: the restored runtime path is unavailable."
    elif [[ -f "${rollback_dir}/install-absent" && -f "${rollback_dir}/install-replace-ready" ]]; then
      [[ ! -e "${install_dir}" ]] || rm -rf -- "${install_dir}"
    fi
    for name in install-parameters version installed.json managed-path-acl; do
      if [[ -e "${rollback_dir}/state/${name}" ]]; then cp -a -- "${rollback_dir}/state/${name}" "${state_dir}/${name}"; else rm -f -- "${state_dir}/${name}"; fi
    done
    if [[ -e "${rollback_dir}/openresty.service" ]]; then
      cp -a -- "${rollback_dir}/openresty.service" "${unit_file}"
    else
      rm -f -- "${unit_file}"
    fi
    : >"${rollback_dir}/restored"
  fi
  if systemd_available; then
    systemctl daemon-reload
    if [[ -e "${rollback_dir}/managed-was-enabled" ]]; then
      systemctl enable "${service_name}.service" 2>/dev/null || true
    else
      systemctl disable "${service_name}.service" 2>/dev/null || true
    fi
    if [[ -e "${rollback_dir}/legacy-was-enabled" ]]; then systemctl enable "${legacy_service_name}.service" 2>/dev/null || true; fi
  fi
  if [[ -r "${rollback_dir}/active-service" ]]; then
    read -r active_service <"${rollback_dir}/active-service"
    case "${active_service}" in
      managed) systemctl start "${service_name}.service" ;;
      legacy) systemctl start "${legacy_service_name}.service" ;;
      direct) start_openresty ;;
      *) die "OpenResty rollback runtime marker is invalid." ;;
    esac
    openresty_is_running || die "RECOVERY_SERVICE_FAILED: the original OpenResty runtime did not restart."
  fi
  rm -f -- "${state_dir}/pending-version"
  rm -rf -- "${rollback_dir}"
}
load_install_parameters

openresty_phpmyadmin_detected() {
  [[ -f "${state_root}/phpmyadmin/installed.json" ]] && return 0
  for candidate in /data/wwwroot/phpMyAdmin /data/wwwroot/phpmyadmin /data/wwwroot/default/phpMyAdmin /data/wwwroot/default/phpmyadmin /usr/share/phpmyadmin; do
    [[ -e "${candidate}" ]] && return 0
  done
  return 1
}
openresty_php_fpm_ready() {
  local unit
  if command -v systemctl >/dev/null 2>&1; then
	    for unit in php-fpm.service php-fpm-8.3.service php-fpm-8.2.service php-fpm-8.1.service php-fpm-7.4.service php-fpm-7.0.service php-fpm-5.6.service php8.3-fpm.service php8.2-fpm.service php8.1-fpm.service php7.4-fpm.service php7.0-fpm.service php5.6-fpm.service; do
      systemctl is-active --quiet "${unit}" 2>/dev/null || continue
      [[ -S "${php_fpm_socket}" ]] && return 0
    done
    return 1
  fi
  [[ -S "${php_fpm_socket}" ]]
}
openresty_report_phpmyadmin_integration() {
  openresty_phpmyadmin_detected || return 0
  if ! openresty_php_fpm_ready; then
    printf 'WARNING: OPENRESTY_PHPMYADMIN_INTEGRATION_PENDING: phpMyAdmin was detected, but PHP-FPM socket %s is unavailable. OpenResty installation succeeded; phpMyAdmin access was not verified.\n' "${php_fpm_socket}" >&2
    emit_progress 95 OPENRESTY_PHPMYADMIN_INTEGRATION_PENDING "phpMyAdmin detected, but PHP-FPM integration is unavailable"
    return 0
  fi
  local php_probe php_response php_status php_body response http_status body
  php_probe="${web_root}/default/.oneinstack-php-probe-${BASHPID}.php"
  printf '%s\n' '<?php echo "oneinstack-php-ok";' >"${php_probe}"
  chown "${run_user}:${run_group}" "${php_probe}"
  php_response="$(curl --proto '=http' --connect-timeout 5 --max-time 10 --silent --show-error --output - --write-out $'\n%{http_code}' "http://127.0.0.1:${openresty_port}/$(basename -- "${php_probe}")" || true)"
  php_status="${php_response##*$'\n'}"
  php_body="${php_response%$'\n'*}"
  rm -f -- "${php_probe}"
  if [[ ! "${php_status}" =~ ^2[0-9][0-9]$ || "${php_body}" != *oneinstack-php-ok* ]]; then
    printf 'WARNING: OPENRESTY_PHPMYADMIN_INTEGRATION_PENDING: phpMyAdmin was detected, but the temporary PHP-FPM probe failed. OpenResty installation succeeded; phpMyAdmin access was not verified.\n' >&2
    emit_progress 95 OPENRESTY_PHPMYADMIN_INTEGRATION_PENDING "phpMyAdmin PHP-FPM probe was not verified"
  fi
  response="$(curl --proto '=http' --connect-timeout 5 --max-time 10 --silent --show-error --output - --write-out $'\n%{http_code}' "http://127.0.0.1:${openresty_port}/phpMyAdmin/index.php" || true)"
  http_status="${response##*$'\n'}"
  body="${response%$'\n'*}"
  if [[ ! "${http_status}" =~ ^2[0-9][0-9]$ || -z "${body}" ]]; then
    printf 'WARNING: OPENRESTY_PHPMYADMIN_INTEGRATION_PENDING: phpMyAdmin was detected, but /phpMyAdmin/index.php did not return a verified response. OpenResty installation succeeded; phpMyAdmin access was not verified.\n' >&2
    emit_progress 95 OPENRESTY_PHPMYADMIN_INTEGRATION_PENDING "phpMyAdmin HTTP integration was not verified"
  fi
  return 0
}

# Project backport: official Nginx commits 2c84628229bdeedd16db5980af6e8fdf754cc80d
# and a12a232e6472b39a53b5e31266846843e142950d. Postimages match the
# corresponding files in the GPG-verified Nginx 1.31.10 release exactly.
openresty_security_patch_file="${component_dir}/patches/nginx-write-progress.patch"
openresty_security_patch_sha256="f7e5fd1927416952fddce75cdab256fd2343e55984b1b69ed8d69515ef7c9ead"
openresty_security_build_id="oneinstack-openresty-${package_version}-nginx-send-progress-20261123"

validate_openresty_source_patch() {
  require_command sha256sum
  [[ -f "${openresty_security_patch_file}" && ! -L "${openresty_security_patch_file}" ]] || die "OPENRESTY_PATCH_MISSING: refresh the component or offline Bundle; the pinned Nginx TLS progress backport is required."
  printf '%s  %s\n' "${openresty_security_patch_sha256}" "${openresty_security_patch_file}" | sha256sum --check --status || die "OPENRESTY_PATCH_CHECKSUM_MISMATCH: the pinned security backport is invalid."
}
validate_openresty_security_installation() {
  [[ "${software_version}" == 1.31.9.1 ]] || die "OPENRESTY_SECURITY_UPDATE_REQUIRED: select a published OpenResty 1.31.9.1 package with the Nginx TLS progress backport. Historical runtimes remain available for maintenance."
  validate_openresty_source_patch
  local installed
  installed="$(managed_openresty_version || true)"
  if [[ -n "${installed}" ]]; then
    [[ "${installed}" =~ ^1\.[0-9]+\.[0-9]+\.[0-9]+$ ]] || die "OPENRESTY_VERSION_UNKNOWN: verify the installed branch before replacement."
    [[ "$(printf '%s\n' "${installed}" "${software_version}" | sort -V | head -n1)" == "${installed}" ]] || die "OPENRESTY_DOWNGRADE_UNSUPPORTED: refusing to replace a newer installed runtime."
  fi
}
require_no_openresty_pending_transaction() {
  [[ ! -e "${rollback_dir}" && ! -e "${state_dir}/pending-version" ]] || die "RECOVERY_PENDING: finish or restore the original OpenResty installation task before starting another change."
}
validate_openresty_transaction_owner() {
  [[ ! -e "${state_dir}/pending-version" || -d "${rollback_dir}" ]] || die "RECOVERY_METADATA_MISSING: preserve the incomplete installation and restore its original recovery metadata before continuing."
  [[ ! -d "${rollback_dir}" ]] || { [[ -f "${rollback_dir}/owner" && "$(cat "${rollback_dir}/owner")" == "${ONEINSTACK_TASK_ID:-manual}" ]] || die "RECOVERY_OWNERSHIP_MISMATCH: this OpenResty recovery point belongs to another task."; }
}
apply_openresty_security_patch() {
  local root="$1/bundle/nginx-1.31.9"
  validate_openresty_source_patch
  require_command patch
  [[ -d "${root}" ]] || die "OPENRESTY_SOURCE_LAYOUT_MISMATCH: expected the pinned Nginx 1.31.9 source tree."
  printf '%s  %s\n' '381e4c2e4f2bcafcb52ca0ec779219be7df8e0b7c2473670dcd024dfa8fea400' "${root}/src/core/ngx_output_chain.c" 'f3e6944e997eeaa9eab69b80b185848a48f235778b79be77a95b6b4fdaa7d8d1' "${root}/src/http/ngx_http_write_filter_module.c" | sha256sum --check --status || die "OPENRESTY_SOURCE_LAYOUT_MISMATCH: security patch preimages differ."
  patch --batch --forward --fuzz=0 -p1 -d "${root}" -i "${openresty_security_patch_file}" || die "OPENRESTY_PATCH_FAILED: the fixed security backport could not be applied."
  printf '%s  %s\n' '033cfd47168b1154f4d0f30f052c4133e41f6d8b5a5edc70d3ce3a5bfc8183bf' "${root}/src/core/ngx_output_chain.c" '2b75a8325d8c7e1cb55e81d6959e4172638c844c83f84a08c845be3418e8832f' "${root}/src/http/ngx_http_write_filter_module.c" | sha256sum --check --status || die "OPENRESTY_PATCH_FAILED: patched bytes do not match the verified official fix."
}
validate_openresty_security_build() {
  local details
  [[ "${software_version}" == 1.31.9.1 ]] || return 0
  details="$("$(openresty_runtime_binary)" -V 2>&1)" || die "OPENRESTY_RUNTIME_UNAVAILABLE: cannot inspect the managed binary."
  grep -Fq -- "${openresty_security_build_id}" <<<"${details}" || die "OPENRESTY_SECURITY_UPDATE_REQUIRED: the runtime lacks this component security build identity."
}


openresty_dependency_roots() {
  case "${package_manager}" in
    apt) printf '%s\n' acl build-essential patch ca-certificates curl gnupg iproute2 libpcre2-dev libreadline-dev libssl-dev perl tar zlib1g-dev ;;
    dnf|yum)
      local pcre=pcre2-devel ssl=openssl-devel curl_package=curl
      if [[ "${os_id}:${os_major}" == centos:7 ]]; then pcre=pcre-devel; ssl=openssl11-devel; fi
      rpm -q curl-minimal >/dev/null 2>&1 && curl_package=curl-minimal
      printf '%s\n' acl gcc gcc-c++ make patch ca-certificates "${curl_package}" gnupg2 iproute "${pcre}" readline-devel "${ssl}" perl tar gzip zlib-devel
      ;;
    zypper) printf '%s\n' acl gcc gcc-c++ make patch ca-certificates curl gpg2 iproute2 libpcre2-devel readline-devel libopenssl-devel perl tar gzip zlib-devel ;;
  esac
}

install_apt_runtime_dependencies() (
  set -Eeuo pipefail
  local package_root="$1" local_repo package index=0 package_arch root_lines
  require_command dpkg-deb
  local -a roots=() missing=() packages=()
  root_lines="$(openresty_dependency_roots)"
  mapfile -t roots <<<"${root_lines}"
  for package in "${roots[@]}"; do
    [[ "$(dpkg-query -W -f='${Status}' "${package}" 2>/dev/null || true)" == 'install ok installed' ]] || missing+=("${package}")
  done
  ((${#missing[@]} > 0)) || return 0
  local_repo="$(mktemp -d /var/tmp/oneinstack-openresty-apt.XXXXXX)"
  trap 'rm -rf -- "${local_repo}"' EXIT
  chmod 0755 -- "${local_repo}"
  install -d -m 0755 -- "${local_repo}/lists/partial" "${local_repo}/archives/partial"
  : >"${local_repo}/Packages"
  mapfile -t packages < <(find "${package_root}" -maxdepth 1 -type f -name '*.deb' -print | sort)
  ((${#packages[@]} > 0)) || die "OFFLINE_DEPENDENCY_MISSING: no native DEB files were bundled."
  for package in "${packages[@]}"; do
    package_arch="$(dpkg-deb -f "${package}" Architecture)"
    [[ "${package_arch}" == "${host_architecture}" || "${package_arch}" == all ]] || die "OFFLINE_DEPENDENCY_ARCH_MISMATCH: bundled DEB architecture ${package_arch} is not ${host_architecture}."
    index=$((index + 1)); install -m 0644 -- "${package}" "${local_repo}/${index}.deb"
    dpkg-deb --field "${local_repo}/${index}.deb" >>"${local_repo}/Packages"
    printf 'Filename: ./%s.deb\nSize: %s\nSHA256: %s\n\n' "${index}" "$(stat -c '%s' -- "${local_repo}/${index}.deb")" "$(sha256sum "${local_repo}/${index}.deb" | awk '{print $1}')" >>"${local_repo}/Packages"
  done
  # Hash-verified Bundle files are the only repository. Request missing runtime
  # roots, keeping already-satisfied system packages and administrator sources.
  printf 'deb [trusted=yes] file:%s ./\n' "${local_repo}" >"${local_repo}/sources.list"
  local -a options=(-o "Dir::Etc::sourcelist=${local_repo}/sources.list" -o Dir::Etc::sourceparts=- -o "Dir::State::lists=${local_repo}/lists" -o "Dir::Cache::archives=${local_repo}/archives" -o Acquire::Languages=none -o APT::Get::List-Cleanup=false)
  apt-get "${options[@]}" update
  DEBIAN_FRONTEND=noninteractive apt-get "${options[@]}" install -y --no-install-recommends --no-remove "${missing[@]}"
)

install_rpm_runtime_dependencies() (
  set -Eeuo pipefail
  local package_root="$1" package local_repo
  local -a roots=() missing=()
  mapfile -t roots < <(openresty_dependency_roots)
  for package in "${roots[@]}"; do
    rpm -q "${package}" >/dev/null 2>&1 || missing+=("${package}")
  done
  ((${#missing[@]} > 0)) || return 0
  [[ -f "${package_root}/repodata/repomd.xml" ]] || die "OFFLINE_DEPENDENCY_MISSING: rebuild the OpenResty Bundle with native RPM repository metadata."
  local_repo="$(mktemp -d /var/tmp/oneinstack-openresty-rpm.XXXXXX)"
  trap 'rm -rf -- "${local_repo}"' EXIT
  install -d -m 0750 -- "${local_repo}/repos" "${local_repo}/cache" "${local_repo}/persist"
  cat >"${local_repo}/repos/openresty.repo" <<EOF
[oneinstack-openresty-local]
name=Checked OpenResty offline dependencies
baseurl=file://${package_root}
enabled=1
gpgcheck=1
metadata_expire=-1
EOF
  # Only missing roots become requests. Installed system packages may satisfy
  # dependencies; do not force every closure RPM into a system-wide upgrade.
  "${package_manager}" --noplugins --disablerepo='*' --enablerepo=oneinstack-openresty-local \
    --setopt="reposdir=${local_repo}/repos" --setopt="cachedir=${local_repo}/cache" \
    --setopt="persistdir=${local_repo}/persist" --setopt=install_weak_deps=False \
    install -y "${missing[@]}" || die "OFFLINE_DEPENDENCY_MISSING: local OpenResty runtime roots or trusted native RPM signing keys are missing."
)
