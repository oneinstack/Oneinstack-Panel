#!/usr/bin/env bash
set -Eeuo pipefail
umask 027

component_id="tengine"
package_version="1.0.29"
software_version="${SOFTWARE_VERSION:-3.2.0}"
tengine_port="${TENGINE_PORT:-80}"
install_dir="${INSTALL_DIR:-/usr/local/tengine}"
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

state_root="${ONEINSTACK_COMPONENT_STATE:-/var/lib/oneinstack/components}"
state_dir="${state_root}/${component_id}"
web_server_migration_root="${ONEINSTACK_WEB_SERVER_MIGRATION_ROOT:-/var/lib/oneinstack/web-server-migration}"
rollback_dir="${state_dir}/rollback"
managed_path_acl_file="${state_dir}/managed-path-acl"
transaction_path_acl_file="${rollback_dir}/path-acl-added"
path_acl_transaction_file=""
service_name="oneinstack-tengine"
unit_file="/etc/systemd/system/${service_name}.service"
tengine_binary="${install_dir}/sbin/tengine"
tengine_pid_file="${install_dir}/logs/tengine.pid"
external_migration_dir="${rollback_dir}/external"
legacy_service_name="nginx"
install_parameters_file="${state_dir}/install-parameters"

die() { echo "ERROR: $*" >&2; exit 1; }
emit_progress() {
  local percent="$1" code="$2" message="$3" fd="${ONEINSTACK_PROGRESS_FD:-}"
  [[ "${fd}" =~ ^[0-9]+$ ]] || return 0
  message="${message//\\/\\\\}"; message="${message//\"/\\\"}"; message="${message//$'\n'/ }"
  printf '{"type":"progress","percent":%s,"code":"%s","message":"%s"}\n' \
    "${percent}" "${code}" "${message}" 1>&"${fd}" 2>/dev/null || true
}
require_root() { [[ "$(id -u)" -eq 0 ]] || die "This action must run as root."; }
require_command() { command -v "$1" >/dev/null 2>&1 || die "Required command not found: $1"; }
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
  case "${value}" in /|/usr|/usr/local|/etc|/var|/data|/home|/root) die "${label} is too broad: ${value}" ;; esac
}
validate_inputs() {
  case "${software_version}" in
    3.2.0) source_sha256="aaaa4f0354e8c473f023b896b641e041dec81c2266b0d39b5b784b103211b972" ;;
    3.1.0) source_sha256="64ed7155c0c904ce0fe7199c21b8eb6c2abfc267278fa8af832c0cb781e864dc" ;;
    *) die "Unsupported Tengine version: ${software_version}; select the Center-published exact release." ;;
  esac
  if [[ "${software_version}" == 3.2.0 ]]; then
    source_url="https://codeload.github.com/alibaba/tengine/tar.gz/42db46458e57000ba51a2bb85e18b81a052cd092"
  else
    source_url="https://mirrors.oneinstack.com/oneinstack/src/tengine-${software_version}.tar.gz"
  fi
  source_archive="tengine-${software_version}.tar.gz"
  [[ "${install_mode}" == "center" || "${install_mode}" == "offline" ]] || die "ONEINSTACK_INSTALL_MODE must be center or offline."
  if [[ "${install_mode}" == "offline" ]]; then
    [[ -n "${offline_package_path}" && "${offline_package_path}" == /* &&
      "$(realpath -m -- "${offline_package_path}")" == "${offline_package_path}" ]] ||
      die "Offline installation requires a normalized absolute Bundle path."
  elif [[ -n "${offline_package_path}" ]]; then
    die "Offline Bundle path cannot be used in Center mode."
  fi
  [[ "${tengine_port}" =~ ^[0-9]+$ && "${tengine_port}" -ge 1 && "${tengine_port}" -le 65535 ]] || die "TENGINE_PORT must be a valid TCP port."
  validate_identifier "${run_user}"; validate_identifier "${run_group}"
  validate_path "${install_dir}" INSTALL_DIR; validate_path "${web_root}" WEB_ROOT
  validate_path "${log_dir}" LOG_DIR; validate_path "${php_fpm_socket}" PHP_FPM_SOCKET
  validate_path "${web_vhost_root}" WEB_VHOST_ROOT
  validate_path "${state_root}" ONEINSTACK_COMPONENT_STATE
	validate_path "${web_server_migration_root}" ONEINSTACK_WEB_SERVER_MIGRATION_ROOT
}
require_config_file_attribute_copy() {
  local copy_help
  require_command cp
  copy_help="$(LC_ALL=C cp --help)"
  [[ "${copy_help}" == *--attributes-only* && "${copy_help}" == *xattr* ]] ||
    die 'TENGINE_CONFIG_METADATA_UNAVAILABLE: cp must support attributes-only and explicit extended-attribute preservation.'
}
preserve_config_file_attributes() {
  local reference_path="$1" candidate_path="$2"
  [[ -f "${reference_path}" && ! -L "${reference_path}" &&
     -f "${candidate_path}" && ! -L "${candidate_path}" ]] ||
    die 'TENGINE_CONFIG_METADATA_UNSUPPORTED: configuration changes require regular control files; original files were not replaced.'
  # Explicit xattr preservation includes ACL/SELinux attributes and fails on
  # copy errors; --preserve=all intentionally ignores those failures.
  cp --attributes-only --preserve=mode,ownership,xattr -- "${reference_path}" "${candidate_path}" ||
    die 'TENGINE_CONFIG_METADATA_COPY_FAILED: original configuration attributes could not be preserved; original file was not replaced.'
}
persist_install_parameters() {
  install -d -m 0750 -- "${state_dir}"
  local temporary
  temporary="$(mktemp "${state_dir}/.install-parameters.XXXXXX")"
  {
    printf 'TENGINE_PORT=%s\n' "${tengine_port}"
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
  local requested_tengine_port="${tengine_port}" requested_install_dir="${install_dir}"
  local requested_web_root="${web_root}" requested_log_dir="${log_dir}"
  local requested_web_vhost_root="${web_vhost_root}" requested_run_user="${run_user}" requested_run_group="${run_group}"
  local requested_php_fpm_socket="${php_fpm_socket}"
  local key value
  while IFS='=' read -r key value; do
    case "${key}" in
      TENGINE_PORT) tengine_port="${value}" ;;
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
  for key in TENGINE_PORT INSTALL_DIR WEB_ROOT LOG_DIR WEB_VHOST_ROOT RUN_USER RUN_GROUP PHP_FPM_SOCKET; do
    marker="ONEINSTACK_PARAMETER_${key}_EXPLICIT"
    [[ "${!marker:-false}" == "true" ]] || continue
    case "${key}" in
      TENGINE_PORT) tengine_port="${requested_tengine_port}" ;;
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
  tengine_binary="${install_dir}/sbin/tengine"
  tengine_pid_file="${install_dir}/logs/tengine.pid"
}
configured_default_site_port() {
  local site_config_file="$1"
  [[ -f "${site_config_file}" ]] || return 0
  sed -nE 's/^[[:space:]]*listen[[:space:]]+([0-9]+)[[:space:]]+default_server.*;/\1/p' \
    "${site_config_file}" | head -n1
}
rewrite_default_site_port() {
  local site_config_file="$1" target_port="$2" candidate
  [[ -f "${site_config_file}" ]] || return 0
  require_config_file_attribute_copy
  candidate="$(mktemp "${site_config_file}.port.XXXXXX")"
  if ! sed -E \
    "s|^([[:space:]]*listen[[:space:]]+)[0-9]+([[:space:]]+default_server.*;)|\\1${target_port}\\2|" \
    "${site_config_file}" >"${candidate}"; then
    rm -f -- "${candidate}"
    die "TENGINE_PORT_REWRITE_FAILED: original site configuration was not replaced."
  fi
  preserve_config_file_attributes "${site_config_file}" "${candidate}"
  mv -f -- "${candidate}" "${site_config_file}"
}
reconcile_default_site_port() {
  local site_config_file="${install_dir}/conf/conf.d/default.conf" detected_port
  detected_port="$(configured_default_site_port "${site_config_file}" || true)"
  if [[ "${ONEINSTACK_PARAMETER_TENGINE_PORT_EXPLICIT:-false}" == "true" ]]; then
    [[ -z "${detected_port}" || "${detected_port}" == "${tengine_port}" ]] ||
      rewrite_default_site_port "${site_config_file}" "${tengine_port}"
    return 0
  fi
  [[ -z "${detected_port}" ]] || tengine_port="${detected_port}"
}
check_host() {
  [[ -r /etc/os-release ]] || die "/etc/os-release is unavailable."
  source /etc/os-release
  os_id="${ID:-}"
  os_release_name="${NAME:-} ${PRETTY_NAME:-}"
  if [[ "${os_id}" == "centos" && "${os_release_name}" == *"Stream"* ]]; then
    os_id="centos-stream"
  fi
  os_version="${VERSION_ID:-}"
  os_major="${os_version%%.*}"
  case "${os_id}" in
    ubuntu)
      case "${os_version}" in 22.04|24.04|26.04) os_family="debian" ;; *) die "Unsupported Ubuntu release: ${os_version}" ;; esac ;;
    debian)
      case "${os_major}" in 11|12|13) os_family="debian" ;; *) die "Unsupported Debian release: ${os_version}" ;; esac ;;
    centos)
      case "${os_major}" in 7) os_family="rhel" ;; *) die "Unsupported CentOS release: ${os_version}" ;; esac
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
        acl build-essential ca-certificates curl iproute2 libpcre2-dev libssl-dev perl tar zlib1g-dev
      ;;
    rhel)
      local package_manager="dnf"
      command -v "${package_manager}" >/dev/null 2>&1 || package_manager="yum"
      local pcre_devel="pcre2-devel"
      [[ "${os_id}" == "centos" && "${os_major}" == "7" ]] && pcre_devel="pcre-devel"
      local packages=(acl gcc gcc-c++ make ca-certificates iproute "${pcre_devel}" openssl-devel perl tar gzip zlib-devel)
      command -v curl >/dev/null 2>&1 || packages+=(curl)
      "${package_manager}" install -y "${packages[@]}"
      ;;
    suse)
      zypper --non-interactive refresh
      zypper --non-interactive install --no-recommends \
        acl gcc gcc-c++ make ca-certificates curl iproute2 libpcre2-devel libopenssl-devel perl tar gzip zlib-devel
      ;;
	  esac
}
offline_package_dir() {
	[[ -n "${offline_package_path}" ]] || die "Offline installation requires ONEINSTACK_OFFLINE_PACKAGE_PATH."
	printf '%s/packages/%s/%s/%s\n' "${offline_package_path}" "${os_id}" "${os_version}" "${host_architecture}"
}
validate_offline_bundle() {
  local package_dir="$(offline_package_dir)"
  [[ -d "${offline_package_path}" ]] || die "Offline Tengine Bundle is unavailable."
  [[ "${ONEINSTACK_OFFLINE_BUNDLE_ID:-}" =~ ^sha256:[0-9a-f]{64}$ && "${ONEINSTACK_OFFLINE_BUNDLE_DIGEST:-}" =~ ^[0-9a-f]{64}$ && "${ONEINSTACK_OFFLINE_BUNDLE_ID}" == "sha256:${ONEINSTACK_OFFLINE_BUNDLE_DIGEST}" ]] || die "OFFLINE_BUNDLE_IDENTITY_MISMATCH: expected the verified Panel-owned Bundle ID and digest."
  if [[ "${package_manager}" == dnf || "${package_manager}" == yum ]]; then
    [[ -f "$(offline_package_dir)/repodata/repomd.xml" ]] || die "OFFLINE_DEPENDENCY_MISSING: rebuild the Tengine Bundle with native RPM repository metadata."
  fi
  [[ -f "${offline_package_path}/manifest.yaml" ]] || die "Offline Bundle manifest is missing."
  [[ -f "${offline_package_path}/files.sha256" ]] || die "Offline Bundle checksum file is missing."
  [[ -f "${offline_package_path}/bundle-info" ]] || die "Offline Bundle metadata is missing."
  grep -Fxq "component=tengine" "${offline_package_path}/bundle-info" || die "Offline Bundle component metadata is not Tengine."
  grep -Fxq "packageVersion=${package_version}" "${offline_package_path}/bundle-info" || die "Offline Bundle package version metadata does not match Tengine ${package_version}."
  grep -Fxq "softwareVersion=${software_version}" "${offline_package_path}/bundle-info" || die "Offline Bundle software version metadata does not match Tengine ${software_version}."
  grep -Fxq "osId=${os_id}" "${offline_package_path}/bundle-info" || die "Offline Bundle OS metadata does not match this host."
  grep -Fxq "osVersion=${os_version}" "${offline_package_path}/bundle-info" || die "Offline Bundle OS version metadata does not match this host."
  grep -Fxq "architecture=${host_architecture}" "${offline_package_path}/bundle-info" || die "Offline Bundle architecture metadata does not match this host."
  [[ -d "${package_dir}" ]] || die "Offline Tengine dependencies are missing for this host."
  [[ -f "${offline_package_path}/artifacts/${host_architecture}/${source_archive}" ]] || die "Offline Tengine ${software_version} source artifact is missing."
  for required_script in precheck.sh install.sh configure.sh verify.sh status.sh start.sh stop.sh restart.sh reload.sh rollback.sh uninstall.sh config.sh; do
    [[ -x "${offline_package_path}/scripts/${required_script}" ]] || die "Offline Tengine lifecycle script is missing: ${required_script}"
  done
  find "${package_dir}" -maxdepth 1 -type f \( -name '*.deb' -o -name '*.rpm' \) -print -quit | grep -q . || die "Offline Tengine dependency packages are missing."
  local acl_package_pattern='acl-[0-9]*.rpm'
  [[ "${package_manager}" != apt ]] || acl_package_pattern='acl_*.deb'
  find "${package_dir}" -maxdepth 1 -type f -name "${acl_package_pattern}" -print -quit | grep -q . ||
    die "OFFLINE_BUNDLE_DEPENDENCY_MISSING: Offline Tengine Bundle must include the acl package for this host."
  (cd "${offline_package_path}" && sha256sum -c files.sha256 --status) || die "Offline Bundle checksum verification failed."
  local native_package native_arch native_name acl_count=0 expected_arch
  while IFS= read -r native_package; do
    if [[ "${package_manager}" == apt ]]; then
      [[ "${native_package}" == *.deb ]] || die "OFFLINE_DEPENDENCY_FORMAT_MISMATCH: only native DEB files are accepted."
      native_arch="$(dpkg-deb -f "${native_package}" Architecture)"; native_name="$(dpkg-deb -f "${native_package}" Package)"
      [[ "${native_arch}" == "${host_architecture}" || "${native_arch}" == all ]] || die "OFFLINE_DEPENDENCY_ARCH_MISMATCH: foreign DEB."
    else
      [[ "${native_package}" == *.rpm ]] || die "OFFLINE_DEPENDENCY_FORMAT_MISMATCH: only native RPM files are accepted."
      expected_arch=x86_64; [[ "${host_architecture}" != arm64 ]] || expected_arch=aarch64
      native_arch="$(rpm -qp --qf '%{ARCH}' "${native_package}" 2>/dev/null)"; native_name="$(rpm -qp --qf '%{NAME}' "${native_package}" 2>/dev/null)"
      [[ "${native_arch}" == "${expected_arch}" || "${native_arch}" == noarch ]] || die "OFFLINE_DEPENDENCY_ARCH_MISMATCH: foreign RPM."
    fi
    [[ "${native_name}" != acl ]] || acl_count=$((acl_count+1))
  done < <(find "${package_dir}" -maxdepth 1 -type f \( -name '*.deb' -o -name '*.rpm' \) -print | sort)
  [[ "${acl_count}" == 1 ]] || die "OFFLINE_DEPENDENCY_MISSING: exactly one native acl package is required."
  grep -Eq '^[[:space:]]+id:[[:space:]]+tengine[[:space:]]*$' "${offline_package_path}/manifest.yaml" || die "Offline Bundle component is not Tengine."
  grep -Eq "^[[:space:]]+version:[[:space:]]+${package_version//./\\.}[[:space:]]*$" "${offline_package_path}/manifest.yaml" || die "Offline Bundle package version does not match Tengine ${package_version}."
}
install_dependencies_offline() {
  local package_dir
  validate_offline_bundle
  package_dir="$(offline_package_dir)"
  case "${package_manager}" in
    apt) install_apt_runtime_dependencies "${package_dir}" ;;
    dnf|yum) install_rpm_runtime_dependencies "${package_dir}" ;;
    zypper) die "OFFLINE_DEPENDENCY_UNQUALIFIED: native SUSE offline repository and signature verification must be qualified before use." ;;
  esac
}

ensure_account() {
  getent group "${run_group}" >/dev/null || groupadd --system "${run_group}"
  id "${run_user}" >/dev/null 2>&1 || useradd --system --gid "${run_group}" --home-dir /nonexistent --shell /usr/sbin/nologin "${run_user}"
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
    # ACL utilities are installed by install.sh. Check every path type now,
    # then repeat ACL inspection after dependency installation.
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
  if [[ -n "${path_acl_transaction_file:-}" && -f "${path_acl_transaction_file:-}" ]] &&
    ! grep -Fqx -- "${record}" "${path_acl_transaction_file:-}"; then
    printf '%s\n' "${record}" >>"${path_acl_transaction_file:-}"
    chmod 0600 "${path_acl_transaction_file:-}"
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
    runtime_access_as "${acl_user}" -x "${current_path}" ||
      die "${acl_user} still cannot traverse ${current_path} after applying the managed ACL."
  done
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
  chmod 0755 "${install_dir}" "${install_dir}/sbin" "${tengine_binary}"
  ensure_runtime_path_traversal "${run_user}" "${web_root}" "WEB_ROOT"
  ensure_runtime_path_traversal "${run_user}" "$(dirname -- "${log_dir}")" "LOG_DIR"
  ensure_runtime_directory_write "${run_user}" "${log_dir}" "LOG_DIR"
  emit_progress 20 permissions.runtime.applied "Tengine web and log directory permissions applied"
}
verify_runtime_permissions() {
  require_command runuser
  runtime_access_as "${run_user}" -x "${web_root}" ||
    die "Tengine worker user cannot traverse the managed web root."
  runtime_access_as "${run_user}" -x "${web_root}/default" ||
    die "Tengine worker user cannot traverse the default web root."
  runtime_access_as "${run_user}" -r "${web_root}/default" ||
    die "Tengine worker user cannot read the default web root."
  runtime_access_as "${run_user}" -w "${log_dir}" ||
    die "Tengine worker user cannot write the managed log directory."
  emit_progress 25 permissions.runtime.verified "Tengine runtime access verified as ${run_user}"
}
remove_managed_path_acl_entries() {
  local records_file="$1" acl_user acl_path expected_permissions current_permissions prior_acl applied_acl_hash current_acl_hash acl_backup
  [[ -f "${records_file}" ]] || return 0
  if ! command -v getfacl >/dev/null 2>&1 || ! command -v setfacl >/dev/null 2>&1; then
    printf 'WARNING: managed Tengine path ACL could not be restored because ACL utilities are unavailable.\n' >&2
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
          acl_backup="$(mktemp "${state_dir}/.tengine-acl-restore.XXXXXX")" || continue
          if printf '%s' "${prior_acl}" | base64 -d >"${acl_backup}" &&
            setfacl --set-file="${acl_backup}" -- "${acl_path}"; then
            rm -f -- "${acl_backup}"
            continue
          fi
          rm -f -- "${acl_backup}"
          printf 'WARNING: managed Tengine path ACL could not be restored for %s.\n' "${acl_path}" >&2
        else
          setfacl --no-mask -x "u:${acl_user}" -- "${acl_path}" ||
            printf 'WARNING: managed Tengine ACL entry could not be removed for %s.\n' "${acl_path}" >&2
        fi
      else
        setfacl --no-mask -x "u:${acl_user}" -- "${acl_path}" ||
          printf 'WARNING: managed Tengine path ACL could not be restored for %s.\n' "${acl_path}" >&2
      fi
    elif [[ -n "${current_permissions}" ]]; then
      printf 'WARNING: managed Tengine path ACL for %s was changed externally and was preserved.\n' "${acl_path}" >&2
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
  local destination="$1" attempt code
  if [[ "${install_mode}" == "offline" ]]; then
    local offline_source="${offline_package_path}/artifacts/${host_architecture}/${source_archive}"
    [[ -f "${offline_source}" ]] || die "Offline Tengine source is missing."
    cp -- "${offline_source}" "${destination}"
  else
    # Older supported curl versions do not offer --retry-all-errors, and
    # --retry alone does not retry CURLE_PARTIAL_FILE (18).
    for attempt in 1 2 3; do
      if curl --proto '=https' --tlsv1.2 --fail --location --retry 3 --connect-timeout 20 --output "${destination}" "${source_url}"; then
        break
      else
        code=$?
      fi
      rm -f -- "${destination}"
      if [[ "${code}" != 18 || "${attempt}" == 3 ]]; then
        printf 'TENGINE_SOURCE_DOWNLOAD_FAILED: curl exit %s, attempt %s/3.\n' "${code}" "${attempt}" >&2
        return "${code}"
      fi
      printf 'WARNING: retrying incomplete Tengine source download (%s/3).\n' "${attempt}" >&2
      sleep "${attempt}"
    done
  fi
  printf '%s  %s\n' "${source_sha256}" "${destination}" | sha256sum --check --status || die "Tengine source checksum verification failed."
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
legacy_tengine_service_matches() {
  systemd_available || return 1
  [[ -x "${tengine_binary}" || -x "${install_dir}/sbin/nginx" ]] || return 1
  local exec_start="$(systemctl_property_value "${legacy_service_name}.service" ExecStart)"
  [[ "${exec_start}" == *"${tengine_binary}"* || "${exec_start}" == *"${install_dir}/sbin/nginx"* ]]
}
legacy_tengine_is_active() {
  legacy_tengine_service_matches || return 1
  systemctl is-active --quiet "${legacy_service_name}.service"
}
legacy_tengine_is_enabled() {
  legacy_tengine_service_matches || return 1
  systemctl is-enabled --quiet "${legacy_service_name}.service"
}
adopt_legacy_tengine_enablement() {
  legacy_tengine_service_matches || return 0
  if legacy_tengine_is_enabled; then
    systemctl disable "${legacy_service_name}.service" 2>/dev/null || true
    systemctl enable "${service_name}.service" 2>/dev/null || true
  fi
}
tengine_runtime_binary() {
  [[ -x "${tengine_binary}" ]] && { printf '%s' "${tengine_binary}"; return 0; }
  [[ -x "${install_dir}/sbin/nginx" ]] && { printf '%s' "${install_dir}/sbin/nginx"; return 0; }
  return 1
}
tengine_main_config() {
  [[ -f "${install_dir}/conf/tengine.conf" ]] && { printf '%s' "${install_dir}/conf/tengine.conf"; return 0; }
  [[ -f "${install_dir}/conf/nginx.conf" ]] && { printf '%s' "${install_dir}/conf/nginx.conf"; return 0; }
  return 1
}
tengine_runtime_pid_file() {
  [[ -f "${install_dir}/logs/tengine.pid" ]] && { printf '%s' "${install_dir}/logs/tengine.pid"; return 0; }
  printf '%s' "${install_dir}/logs/nginx.pid"
}
tengine_is_running() {
  if systemd_available; then
    systemctl is-active --quiet "${service_name}.service" && return 0
    legacy_tengine_is_active && return 0
    return 1
  fi
  local pid=""
  runtime_pid_file="$(tengine_runtime_pid_file || true)"
  [[ -r "${runtime_pid_file}" ]] && read -r pid <"${runtime_pid_file}"
  [[ "${pid}" =~ ^[0-9]+$ ]] && kill -0 "${pid}" 2>/dev/null
}
external_tengine_detected() { return 1; }
snapshot_external_tengine() { return 0; }
snapshot_managed_tengine_config() {
  [[ -d "${install_dir}/conf" ]] || return 0
  local snapshot="${web_server_migration_root}/tengine/$(date -u +%Y%m%dT%H%M%SZ)-$$"
  install -d -m 0700 -- "${snapshot}"
  cp -a -- "${install_dir}/conf" "${snapshot}/config"
  printf '%s\n' tengine >"${snapshot}/component"
  emit_progress 12 migration.config.snapshot "Preserved Tengine virtual-host configuration for the next Web server"
}
migrate_external_tengine_config() {
  [[ -d "${external_migration_dir}/config" ]] || return 0
  local source destination index=0
  shopt -s nullglob
  for source in "${external_migration_dir}/config/conf.d/"*.conf \
    "${external_migration_dir}/config/sites-enabled/"*; do
    [[ -f "${source}" && ! -L "${source}" ]] || continue
    if grep -Eq '/etc/tengine|include[[:space:]]+[^;]*\*' "${source}"; then
      die "External Tengine configuration cannot be migrated safely: $(basename -- "${source}")"
    fi
    index=$((index + 1))
    destination="${install_dir}/conf/conf.d/migrated-$(printf '%03d' "${index}")-$(basename -- "${source}")"
    install -m 0640 -- "${source}" "${destination}"
    emit_progress 55 migration.config.copied "Migrated Tengine virtual-host configuration $(basename -- "${source}")"
  done
  shopt -u nullglob
}
commit_external_tengine() {
  return 0
}
start_tengine() {
  if systemd_available; then
    if [[ -x "${tengine_binary}" ]]; then
      systemctl start "${service_name}.service"
    elif legacy_tengine_service_matches; then
      systemctl start "${legacy_service_name}.service"
    else
      systemctl start "${service_name}.service"
    fi
    return
  fi
  local runtime_binary runtime_config
  runtime_binary="$(tengine_runtime_binary)"
  runtime_config="$(tengine_main_config)"
  "${runtime_binary}" -p "${install_dir}/" -c "${runtime_config}"
}
stop_tengine() {
  if systemd_available; then
    if systemctl is-active --quiet "${service_name}.service"; then
      systemctl stop "${service_name}.service" || return 1
    fi
    if legacy_tengine_service_matches && legacy_tengine_is_active; then
      systemctl stop "${legacy_service_name}.service" || return 1
    fi
    local attempt
    for attempt in {1..30}; do
      tengine_is_running || return 0
      sleep 1
    done
    die "Tengine did not stop within 30 seconds."
    return
  fi
  tengine_is_running || return 0
  local runtime_binary runtime_config
  runtime_binary="$(tengine_runtime_binary)"
  runtime_config="$(tengine_main_config)"
  "${runtime_binary}" -p "${install_dir}/" -c "${runtime_config}" -s quit || return 1
  local attempt
  for attempt in {1..30}; do
    tengine_is_running || return 0
    sleep 1
  done
  die "Tengine did not stop within 30 seconds."
}
reload_tengine() {
  if systemd_available; then
    if systemctl is-active --quiet "${service_name}.service"; then
      systemctl reload "${service_name}.service"
    elif legacy_tengine_service_matches; then
      systemctl reload "${legacy_service_name}.service"
    else
      systemctl reload "${service_name}.service"
    fi
    return
  fi
  runtime_binary="$(tengine_runtime_binary)"
  runtime_config="$(tengine_main_config)"
  "${runtime_binary}" -p "${install_dir}/" -c "${runtime_config}" -s reload
}
prepare_rollback() {
  require_no_tengine_pending_transaction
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
  [[ ! -e "${unit_file}" ]] || cp -a -- "${unit_file}" "${rollback_dir}/tengine.service"
  : >"${transaction_path_acl_file}"
  chmod 0600 "${transaction_path_acl_file}"
  if systemd_available; then
    if systemctl is-enabled --quiet "${service_name}.service" 2>/dev/null; then : >"${rollback_dir}/managed-was-enabled"; fi
    if legacy_tengine_is_enabled; then : >"${rollback_dir}/legacy-was-enabled"; fi
    if systemctl is-active --quiet "${service_name}.service"; then
      printf 'managed\n' >"${rollback_dir}/active-service"
    elif legacy_tengine_is_active; then
      printf 'legacy\n' >"${rollback_dir}/active-service"
    fi
  elif tengine_is_running; then
    printf 'direct\n' >"${rollback_dir}/active-service"
  fi
  : >"${rollback_dir}/metadata-ready"
  if tengine_is_running; then stop_tengine; fi
  ! tengine_is_running || die "SNAPSHOT_SERVICE_ACTIVE: Tengine must stop before replacing its runtime."
  if [[ -e "${install_dir}" ]]; then
    # Perl rename(2) cannot silently fall back to a partial cross-device copy.
    perl -e 'rename($ARGV[0], $ARGV[1]) or die "atomic runtime snapshot failed: $!\n"' -- "${install_dir}" "${rollback_dir}/install"
  else
    : >"${rollback_dir}/install-absent"
  fi
  : >"${rollback_dir}/install-replace-ready"
  snapshot_external_tengine
}
restore_rollback() {
  validate_tengine_transaction_owner
  local active_service="" name
  [[ -d "${rollback_dir}" ]] || die "No Tengine rollback point is available."
  if [[ ! -f "${rollback_dir}/metadata-ready" ]]; then
    # Runtime/service mutation occurs only after this barrier.
    rm -rf -- "${rollback_dir}"
    echo "Tengine recovery metadata was incomplete; the original runtime was not changed."
    return 0
  fi
  require_command perl
  stop_tengine || die "RECOVERY_SERVICE_ACTIVE: stop failed; preserving the live runtime and recovery point."
  ! tengine_is_running || die "RECOVERY_SERVICE_ACTIVE: preserving the live runtime and recovery point."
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
    if [[ -e "${rollback_dir}/tengine.service" ]]; then
      cp -a -- "${rollback_dir}/tengine.service" "${unit_file}"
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
      direct) start_tengine ;;
      *) die "Tengine rollback runtime marker is invalid." ;;
    esac
    tengine_is_running || die "RECOVERY_SERVICE_FAILED: the original Tengine runtime did not restart."
  fi
  rm -f -- "${state_dir}/pending-version"
  rm -rf -- "${rollback_dir}"
}
load_install_parameters

tengine_phpmyadmin_detected() {
  [[ -f "${state_root}/phpmyadmin/installed.json" ]] && return 0
  for candidate in /data/wwwroot/phpMyAdmin /data/wwwroot/phpmyadmin /data/wwwroot/default/phpMyAdmin /data/wwwroot/default/phpmyadmin /usr/share/phpmyadmin; do
    [[ -e "${candidate}" ]] && return 0
  done
  return 1
}
tengine_php_fpm_ready() {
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
tengine_report_phpmyadmin_integration() {
  tengine_phpmyadmin_detected || return 0
  if ! tengine_php_fpm_ready; then
    printf 'WARNING: TENGINE_PHPMYADMIN_INTEGRATION_PENDING: phpMyAdmin was detected, but PHP-FPM socket %s is unavailable. Tengine installation succeeded; phpMyAdmin access was not verified.\n' "${php_fpm_socket}" >&2
    emit_progress 95 phpmyadmin_integration_pending "phpMyAdmin detected, but PHP-FPM integration is unavailable"
    return 0
  fi
  local php_probe php_response php_status php_body response http_status body
  php_probe="${web_root}/default/.oneinstack-php-probe-${BASHPID}.php"
  printf '%s\n' '<?php echo "oneinstack-php-ok";' >"${php_probe}"
  chown "${run_user}:${run_group}" "${php_probe}"
  php_response="$(curl --proto '=http' --connect-timeout 5 --max-time 10 --silent --show-error --output - --write-out $'\n%{http_code}' "http://127.0.0.1:${tengine_port}/$(basename -- "${php_probe}")" || true)"
  php_status="${php_response##*$'\n'}"
  php_body="${php_response%$'\n'*}"
  rm -f -- "${php_probe}"
  if [[ ! "${php_status}" =~ ^2[0-9][0-9]$ || "${php_body}" != *oneinstack-php-ok* ]]; then
    printf 'WARNING: TENGINE_PHPMYADMIN_INTEGRATION_PENDING: phpMyAdmin was detected, but the temporary PHP-FPM probe failed. Tengine installation succeeded; phpMyAdmin access was not verified.\n' >&2
    emit_progress 95 phpmyadmin_integration_pending "phpMyAdmin PHP-FPM probe was not verified"
  fi
  response="$(curl --proto '=http' --connect-timeout 5 --max-time 10 --silent --show-error --output - --write-out $'\n%{http_code}' "http://127.0.0.1:${tengine_port}/phpMyAdmin/index.php" || true)"
  http_status="${response##*$'\n'}"
  body="${response%$'\n'*}"
  if [[ ! "${http_status}" =~ ^2[0-9][0-9]$ || -z "${body}" ]]; then
    printf 'WARNING: TENGINE_PHPMYADMIN_INTEGRATION_PENDING: phpMyAdmin was detected, but /phpMyAdmin/index.php did not return a verified response. Tengine installation succeeded; phpMyAdmin access was not verified.\n' >&2
    emit_progress 95 phpmyadmin_integration_pending "phpMyAdmin HTTP integration was not verified"
  fi
  return 0
}

runtime_access_as() {
  local access_user="$1" access_mode="$2" access_path="$3"
  case "${access_mode}" in -r|-w|-x) ;; *) die "Unsupported runtime access check: ${access_mode}." ;; esac
  # Bash checks effective access, including named ACLs and supplementary groups.
  # Pass paths as arguments; ignore startup files and exported shell functions.
  runuser -u "${access_user}" -- /bin/bash --noprofile --norc -p -c \
    'builtin test "$1" "$2"' -- "${access_mode}" "${access_path}"
}

require_no_tengine_pending_transaction() {
  [[ ! -e "${rollback_dir}" && ! -e "${state_dir}/pending-version" ]] || die "RECOVERY_PENDING: finish or restore the original Tengine installation task before starting another change."
}
validate_tengine_transaction_owner() {
  [[ ! -e "${state_dir}/pending-version" || -d "${rollback_dir}" ]] || die "RECOVERY_METADATA_MISSING: preserve the incomplete installation and restore its original recovery metadata before continuing."
  [[ ! -d "${rollback_dir}" ]] || { [[ -f "${rollback_dir}/owner" && "$(cat "${rollback_dir}/owner")" == "${ONEINSTACK_TASK_ID:-manual}" ]] || die "RECOVERY_OWNERSHIP_MISMATCH: this Tengine recovery point belongs to another task."; }
}

tengine_security_build_id="oneinstack-tengine-${package_version}-upstream-42db464"
managed_tengine_version() {
  local binary details
  binary="$(tengine_runtime_binary || true)"
  [[ -n "${binary}" ]] || return 0
  details="$("${binary}" -v 2>&1)" || return 1
  sed -nE 's/^Tengine version: Tengine\/([0-9]+\.[0-9]+\.[0-9]+).*$/\1/p' <<<"${details}"
}
validate_tengine_security_installation() {
  [[ "${software_version}" == 3.2.0 ]] || die "TENGINE_SECURITY_UPDATE_REQUIRED: historical3.1.0 is maintenance-only; use a qualified fixed-source package."
  local installed
  installed="$(managed_tengine_version)" || die "TENGINE_VERSION_UNKNOWN: verify the installed runtime before replacement."
  if [[ -n "${installed}" ]]; then
    [[ "${installed}" =~ ^3\.[0-9]+\.[0-9]+$ ]] || die "TENGINE_VERSION_UNKNOWN: refusing an unverified branch transition."
    [[ "$(printf '%s\n' "${installed}" "${software_version}" | sort -V | head -n1)" == "${installed}" ]] || die "TENGINE_DOWNGRADE_UNSUPPORTED: newer runtimes must not be replaced."
  fi
}
validate_tengine_security_build() {
  [[ "${software_version}" == 3.2.0 ]] || return 0
  local details
  details="$("$(tengine_runtime_binary)" -V 2>&1)" || die "TENGINE_RUNTIME_UNAVAILABLE: cannot inspect the managed binary."
  grep -Fq -- "${tengine_security_build_id}" <<<"${details}" || die "TENGINE_SECURITY_UPDATE_REQUIRED: missing pinned-source build identity."
  grep -Fq 'nginx/1.31.10' <<<"${details}" || die "TENGINE_SECURITY_UPDATE_REQUIRED: unexpected embedded Nginx core."
}

tengine_dependency_roots() {
  case "${package_manager}" in
    apt) printf '%s\n' acl build-essential ca-certificates curl iproute2 libpcre2-dev libssl-dev perl tar zlib1g-dev ;;
    dnf|yum)
      local pcre=pcre2-devel ssl=openssl-devel curl_package=curl
      if [[ "${os_id}:${os_major}" == centos:7 ]]; then pcre=pcre-devel; ssl=openssl-devel; fi
      rpm -q curl-minimal >/dev/null 2>&1 && curl_package=curl-minimal
      printf '%s\n' acl gcc gcc-c++ make ca-certificates "${curl_package}" iproute "${pcre}" "${ssl}" perl tar gzip zlib-devel
      ;;
    zypper) printf '%s\n' acl gcc gcc-c++ make ca-certificates curl iproute2 libpcre2-devel libopenssl-devel perl tar gzip zlib-devel ;;
  esac
}

install_apt_runtime_dependencies() (
  set -Eeuo pipefail
  local package_root="$1" local_repo package index=0 package_arch root_lines
  require_command dpkg-deb
  local -a roots=() missing=() packages=()
  root_lines="$(tengine_dependency_roots)"
  mapfile -t roots <<<"${root_lines}"
  for package in "${roots[@]}"; do
    [[ "$(dpkg-query -W -f='${Status}' "${package}" 2>/dev/null || true)" == 'install ok installed' ]] || missing+=("${package}")
  done
  ((${#missing[@]} > 0)) || return 0
  local_repo="$(mktemp -d /var/tmp/oneinstack-tengine-apt.XXXXXX)"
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
  mapfile -t roots < <(tengine_dependency_roots)
  for package in "${roots[@]}"; do
    rpm -q "${package}" >/dev/null 2>&1 || missing+=("${package}")
  done
  ((${#missing[@]} > 0)) || return 0
  [[ -f "${package_root}/repodata/repomd.xml" ]] || die "OFFLINE_DEPENDENCY_MISSING: rebuild the Tengine Bundle with native RPM repository metadata."
  local_repo="$(mktemp -d /var/tmp/oneinstack-tengine-rpm.XXXXXX)"
  trap 'rm -rf -- "${local_repo}"' EXIT
  install -d -m 0750 -- "${local_repo}/repos" "${local_repo}/cache" "${local_repo}/persist"
  cat >"${local_repo}/repos/tengine.repo" <<EOF
[oneinstack-tengine-local]
name=Checked Tengine offline dependencies
baseurl=file://${package_root}
enabled=1
gpgcheck=1
metadata_expire=-1
EOF
  # Only missing roots become requests. Installed system packages may satisfy
  # dependencies; do not force every closure RPM into a system-wide upgrade.
  "${package_manager}" --noplugins --disablerepo='*' --enablerepo=oneinstack-tengine-local \
    --setopt="reposdir=${local_repo}/repos" --setopt="cachedir=${local_repo}/cache" \
    --setopt="persistdir=${local_repo}/persist" --setopt=install_weak_deps=False \
    install -y "${missing[@]}" || die "OFFLINE_DEPENDENCY_MISSING: local Tengine runtime roots or trusted native RPM signing keys are missing."
)
