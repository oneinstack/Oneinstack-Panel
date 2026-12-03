#!/usr/bin/env bash
set -Eeuo pipefail
umask 027

component_id="apache"
component_name="Apache HTTP Server"
package_version="1.0.35"
component_kind="apache"
software_version="${SOFTWARE_VERSION:-}"
install_dir="/usr/local/apache"
data_dir=""
service_name="oneinstack-httpd"
legacy_migrated_active=false
legacy_migrated_enabled=false
systemctl_property_value() {
  local unit="$1" property="$2" output
  [[ -n "${unit}" && -n "${property}" ]] || return 1
  output="$(systemctl show "${unit}" -p "${property}" 2>/dev/null)" || return 1
  case "${output}" in
    "${property}"=*) printf '%s\n' "${output#*=}" ;;
    *) return 1 ;;
  esac
}
migrate_legacy_web_service() {
  [[ "${component_id}" == "nginx" || "${component_id}" == "openresty" ||
    "${component_id}" == "tengine" || "${component_id}" == "apache" ||
    "${component_id}" == "caddy" ]] || return 0
  local legacy_service="nginx.service"
  local legacy_unit
  local target_binary="${install_dir}/sbin/nginx"
  [[ "${component_id}" == "openresty" ]] && target_binary="${install_dir}/nginx/sbin/nginx"
  if [[ "${component_id}" == "apache" ]]; then
    legacy_service="httpd.service"
    target_binary="${install_dir}/bin/httpd"
  elif [[ "${component_id}" == "caddy" ]]; then
    legacy_service="caddy.service"
    target_binary="${install_dir}/bin/caddy"
  fi
	local exec_start fragment active enabled temp_unit
	exec_start="$(systemctl_property_value "${legacy_service}" ExecStart 2>/dev/null || true)"
	[[ "${exec_start}" == *"${target_binary}"* ]] || return 0
	[[ -x "${target_binary}" ]] || return 0
	fragment="$(systemctl_property_value "${legacy_service}" FragmentPath 2>/dev/null || true)"
	if [[ -f "${fragment}" ]]; then
		legacy_unit="${fragment}"
	elif [[ -f "/etc/systemd/system/${legacy_service}" ]]; then
		legacy_unit="/etc/systemd/system/${legacy_service}"
	elif [[ -f "/lib/systemd/system/${legacy_service}" ]]; then
		legacy_unit="/lib/systemd/system/${legacy_service}"
	else
		return 0
	fi
  active=false
  enabled=false
  systemctl is-active --quiet "${legacy_service}" 2>/dev/null && active=true || true
  systemctl is-enabled --quiet "${legacy_service}" 2>/dev/null && enabled=true || true
	temp_unit="/etc/systemd/system/${service_name}.service.oneinstack-migrate"
	install -m 0644 -- "${legacy_unit}" "${temp_unit}" || return 0
	systemctl stop "${legacy_service}" 2>/dev/null || true
	systemctl is-active --quiet "${legacy_service}" 2>/dev/null && return 1 || true
	if ! mv -f -- "${temp_unit}" "/etc/systemd/system/${service_name}.service"; then
		systemctl start "${legacy_service}" 2>/dev/null || true
		return 1
	fi
	if ! systemctl daemon-reload; then
		rm -f -- "/etc/systemd/system/${service_name}.service"
		systemctl start "${legacy_service}" 2>/dev/null || true
		return 1
	fi
  if [[ "${enabled}" == "true" ]]; then
    systemctl disable "${legacy_service}" 2>/dev/null || true
    systemctl enable "${service_name}.service" 2>/dev/null || true
    legacy_migrated_enabled=true
  fi
  if [[ "${active}" == "true" ]]; then
    if ! systemctl start "${service_name}.service"; then
      rm -f -- "/etc/systemd/system/${service_name}.service"
      systemctl daemon-reload
      [[ "${enabled}" == "true" ]] && systemctl enable "${legacy_service}" 2>/dev/null || true
      systemctl start "${legacy_service}" 2>/dev/null || true
      return 1
    fi
    legacy_migrated_active=true
  fi
	  emit_progress 94 migration.service.completed "Migrated ${legacy_service} to ${service_name}.service"
}
managed_service_unit() {
  [[ -n "${service_name}" ]] || return 1
  printf '%s.service\n' "${service_name}"
}
legacy_service_unit() {
  case "${component_id}" in
    nginx|openresty|tengine) printf '%s\n' "nginx.service" ;;
    apache) printf '%s\n' "httpd.service" ;;
    caddy) printf '%s\n' "caddy.service" ;;
    *) return 1 ;;
  esac
}
service_binary_path() {
  case "${component_id}" in
    nginx|tengine) printf '%s\n' "${install_dir}/sbin/nginx" ;;
    openresty) printf '%s\n' "${install_dir}/nginx/sbin/nginx" ;;
    apache) printf '%s\n' "${install_dir}/bin/httpd" ;;
    caddy) printf '%s\n' "${install_dir}/bin/caddy" ;;
    *) return 1 ;;
  esac
}
service_unit_exists() {
  local unit="$1" load_state
  [[ -n "${unit}" ]] || return 1
  load_state="$(systemctl_property_value "${unit}" LoadState 2>/dev/null || true)"
  [[ -n "${load_state}" && "${load_state}" != "not-found" ]]
}
service_unit_active() {
  local unit="$1"
  [[ -n "${unit}" ]] || return 1
  systemctl is-active --quiet "${unit}" 2>/dev/null
}
legacy_service_matches_target() {
  local legacy_unit="$1" target_binary exec_start
  [[ -n "${legacy_unit}" ]] || return 1
  target_binary="$(service_binary_path 2>/dev/null || true)"
  [[ -n "${target_binary}" && -x "${target_binary}" ]] || return 1
  exec_start="$(systemctl_property_value "${legacy_unit}" ExecStart 2>/dev/null || true)"
  [[ "${exec_start}" == *"${target_binary}"* ]]
}
resolve_service_unit() {
  local action="$1" managed_unit legacy_unit
  managed_unit="$(managed_service_unit 2>/dev/null || true)"
  legacy_unit="$(legacy_service_unit 2>/dev/null || true)"
  if [[ -n "${managed_unit}" ]] && service_unit_active "${managed_unit}"; then
    printf '%s\n' "${managed_unit}"
    return 0
  fi
  if [[ -n "${legacy_unit}" ]] &&
    legacy_service_matches_target "${legacy_unit}" &&
    service_unit_active "${legacy_unit}"; then
    printf '%s\n' "${legacy_unit}"
    return 0
  fi
  if [[ -n "${managed_unit}" ]] && service_unit_exists "${managed_unit}"; then
    printf '%s\n' "${managed_unit}"
    return 0
  fi
  case "${action}" in
    start|restart)
      if [[ -n "${legacy_unit}" ]] && legacy_service_matches_target "${legacy_unit}"; then
        migrate_legacy_web_service || true
        if [[ -n "${managed_unit}" ]] && service_unit_exists "${managed_unit}"; then
          printf '%s\n' "${managed_unit}"
          return 0
        fi
        printf '%s\n' "${legacy_unit}"
        return 0
      fi
      ;;
    stop|status|active)
      if [[ -n "${legacy_unit}" ]] && legacy_service_matches_target "${legacy_unit}"; then
        printf '%s\n' "${legacy_unit}"
        return 0
      fi
      ;;
  esac
  [[ -n "${managed_unit}" ]] && printf '%s\n' "${managed_unit}"
}
service_unit_ready() {
  local unit
  [[ -z "${service_name}" ]] && return 0
  unit="$(resolve_service_unit status 2>/dev/null || true)"
  [[ -n "${unit}" ]] || return 1
  service_unit_exists "${unit}"
}

web_server_component() {
  case "${component_id}" in
    nginx|openresty|tengine|apache|caddy) return 0 ;;
    *) return 1 ;;
  esac
}
web_server_config_root() {
  case "${component_id}" in
    nginx|tengine|apache|caddy) printf '%s\n' "${install_dir}/conf" ;;
    openresty) printf '%s\n' "${install_dir}/nginx/conf" ;;
    *) return 1 ;;
  esac
}
web_server_binary() {
  case "${component_id}" in
    nginx|tengine) printf '%s\n' "${install_dir}/sbin/nginx" ;;
    openresty) printf '%s\n' "${install_dir}/nginx/sbin/nginx" ;;
    apache) printf '%s\n' "${install_dir}/bin/httpd" ;;
    caddy) printf '%s\n' "${install_dir}/bin/caddy" ;;
    *) return 1 ;;
  esac
}
web_server_main_config() {
  case "${component_id}" in
    apache) printf '%s\n' "$(web_server_config_root)/httpd.conf" ;;
    caddy) printf '%s\n' "$(web_server_config_root)/Caddyfile" ;;
    *) printf '%s\n' "$(web_server_config_root)/nginx.conf" ;;
  esac
}
web_server_config_syntax() {
  case "${component_id}" in
    nginx|openresty|tengine) printf '%s\n' nginx ;;
    apache) printf '%s\n' apache ;;
    caddy) printf '%s\n' caddy ;;
    *) return 1 ;;
  esac
}
snapshot_web_server_config() {
  web_server_component || return 0
  local source_root snapshot
  source_root="$(web_server_config_root)"
  [[ -d "${source_root}" ]] || return 0
  snapshot="${web_server_migration_root}/${component_id}/$(date -u +%Y%m%dT%H%M%SZ)-$$"
  install -d -m 0700 -- "${snapshot}"
  cp -a -- "${source_root}" "${snapshot}/config"
  printf '%s\n' "${component_id}" >"${snapshot}/component"
  emit_progress 12 migration.config.snapshot "Preserved ${component_name} virtual-host configuration for the next Web server"
}
migrate_existing_web_server_configs() {
  web_server_component || return 0
  local target_syntax target_root source_root
  local snapshots=()
  local relative source_dir target_dir source target migrated=0
  local created=()
  target_syntax="$(web_server_config_syntax)"
  target_root="$(web_server_config_root)"
  shopt -s nullglob
  snapshots=( "${web_server_migration_root}/${component_id}"/*/config )
  if ((${#snapshots[@]} == 0)); then
    shopt -u nullglob
    return 0
  fi
  source_root="${snapshots[${#snapshots[@]} - 1]}"
    for relative in vhost conf.d sites-enabled; do
      source_dir="${source_root}/${relative}"
      [[ -d "${source_dir}" ]] || continue
      target_dir="${target_root}/${relative}"
      install -d -m 0750 -- "${target_dir}"
      for source in "${source_dir}"/*.conf; do
        [[ "${relative}" == "sites-enabled" || -f "${source}" ]] || continue
        [[ -f "${source}" && ! -L "${source}" ]] || continue
        target="${target_dir}/$(basename -- "${source}")"
        if [[ -e "${target}" ]]; then
          if ! cmp -s -- "${source}" "${target}"; then
            for created_target in "${created[@]}"; do rm -f -- "${created_target}"; done
            die "Web server configuration conflict during migration: ${target}"
          fi
          continue
        fi
        install -m 0640 -- "${source}" "${target}"
        created+=("${target}")
        migrated=$((migrated + 1))
        emit_progress 55 migration.config.copied "Migrated Web server configuration $(basename -- "${source}")"
      done
      if [[ "${relative}" == "sites-enabled" ]]; then
        for source in "${source_dir}"/*; do
          [[ -f "${source}" && ! -L "${source}" ]] || continue
          target="${target_dir}/$(basename -- "${source}")"
          if [[ -e "${target}" ]]; then
            if ! cmp -s -- "${source}" "${target}"; then
              for created_target in "${created[@]}"; do rm -f -- "${created_target}"; done
              die "Web server configuration conflict during migration: ${target}"
            fi
            continue
          fi
          install -m 0640 -- "${source}" "${target}"
          created+=("${target}")
          migrated=$((migrated + 1))
          emit_progress 55 migration.config.copied "Migrated Web server configuration $(basename -- "${source}")"
        done
      fi
    done
  shopt -u nullglob
  (( migrated > 0 )) || return 0
  local binary main syntax_valid=false
  binary="$(web_server_binary)"
  main="$(web_server_main_config)"
  case "${target_syntax}" in
    nginx) "${binary}" -t -q -c "${main}" && syntax_valid=true ;;
    apache) "${binary}" -t -f "${main}" && syntax_valid=true ;;
    caddy) "${binary}" validate --config "${main}" --adapter caddyfile && syntax_valid=true ;;
  esac
  if [[ "${syntax_valid}" != "true" ]]; then
    for target in "${created[@]}"; do rm -f -- "${target}"; done
    die "Migrated ${component_name} configuration failed validation; previous files were retained."
  fi
  emit_progress 88 migration.config.validated "Migrated ${component_name} virtual-host configuration validated"
}

state_root="${ONEINSTACK_COMPONENT_STATE:-/var/lib/oneinstack/components}"
web_server_migration_root="${ONEINSTACK_WEB_SERVER_MIGRATION_ROOT:-/var/lib/oneinstack/web-server-migration}"
state_dir="${state_root}/${component_id}"
preserve_data="${PRESERVE_DATA:-true}"
database_password=""

upstream_commit="42d59b33765ad57c455b83bc3d4eb09ed367754a"
upstream_url="https://github.com/oneinstack/oneinstack/archive/${upstream_commit}.tar.gz"
upstream_sha256="65a9164f7d9b6037e0771b28cbd04baec0207c28f556dd78b773853898b53dfa"
upstream_cache="/var/cache/oneinstack/upstream/${upstream_commit}.tar.gz"
install_mode="${ONEINSTACK_INSTALL_MODE:-center}"
offline_package_path="${ONEINSTACK_OFFLINE_PACKAGE_PATH:-}"
upstream_archive=""
work_dir=""

die() { printf 'ERROR: %s\n' "$*" >&2; exit 1; }
emit_progress() {
  local percent="$1" code="$2" message="$3" fd="${ONEINSTACK_PROGRESS_FD:-}"
  [[ "${fd}" =~ ^[0-9]+$ ]] || return 0
  message="${message//\\/\\\\}"; message="${message//\"/\\\"}"; message="${message//$'\n'/ }"
  { printf '{"type":"progress","percent":%s,"code":"%s","message":"%s"}\n' \
      "${percent}" "${code}" "${message}" >&"${fd}"; } 2>/dev/null || true
}
require_root() { [[ "$(id -u)" -eq 0 ]] || die "This action must run as root."; }
require_command() { command -v "$1" >/dev/null 2>&1 || die "Required command not found: $1"; }
validate_managed_path() {
  local value="$1" label="$2"
  [[ -n "${value}" && "${value}" == /* && "$(realpath -m -- "${value}")" == "${value}" ]] ||
    die "${label} must be a normalized absolute path."
  case "${value}" in
    /|/usr|/usr/local|/etc|/var|/data|/home|/root) die "${label} is too broad: ${value}" ;;
  esac
}
option_for_version() {
  case "${software_version}" in
    "2.4.71") printf '%s\n' "1" ;;
    *) die "Unsupported ${component_name} software version: ${software_version}" ;;
  esac
}
validate_inputs() {
  [[ -n "${software_version}" ]] || die "SOFTWARE_VERSION is required."
  option_for_version >/dev/null
  case "${install_mode}" in
    center) ;;
    offline)
	  [[ "${component_id}" == "phpmyadmin" ]] ||
	    die "OFFLINE_MODE_UNSUPPORTED: ${component_name} does not provide a complete offline bundle lifecycle."
      [[ -n "${offline_package_path}" && "${offline_package_path}" == /* &&
        "$(realpath -m -- "${offline_package_path}")" == "${offline_package_path}" ]] ||
        die "ONEINSTACK_OFFLINE_PACKAGE_PATH must be a normalized absolute path."
      [[ -d "${offline_package_path}" ]] || die "Offline component bundle does not exist: ${offline_package_path}"
      [[ -f "${offline_package_path}/manifest.yaml" ]] ||
        die "PHPMA_OFFLINE_BUNDLE_MISSING: manifest.yaml is missing."
      [[ -f "${offline_package_path}/files.sha256" ]] ||
        die "PHPMA_OFFLINE_BUNDLE_MISSING: files.sha256 is missing."
      grep -Eq '^[[:space:]]+id:[[:space:]]+phpmyadmin[[:space:]]*$' \
        "${offline_package_path}/manifest.yaml" ||
        die "PHPMA_OFFLINE_BUNDLE_INVALID: manifest component is not phpmyadmin."
      grep -Eq "^[[:space:]]+version:[[:space:]]+${package_version}[[:space:]]*$" \
        "${offline_package_path}/manifest.yaml" ||
        die "PHPMA_OFFLINE_BUNDLE_INVALID: manifest package version does not match."
      ;;
    *) die "ONEINSTACK_INSTALL_MODE must be center or offline." ;;
  esac
  validate_managed_path "${state_root}" ONEINSTACK_COMPONENT_STATE
  if declare -F web_server_component >/dev/null 2>&1 && web_server_component; then
    validate_managed_path "${web_server_migration_root}" ONEINSTACK_WEB_SERVER_MIGRATION_ROOT
  fi
  if [[ "${install_dir}" != "/usr/lib/jvm" ]]; then
    validate_managed_path "${install_dir}" install_dir
  fi
  if [[ -n "${data_dir}" ]]; then validate_managed_path "${data_dir}" data_dir; fi
  [[ "${preserve_data}" == "true" || "${preserve_data}" == "false" ]] ||
    die "PRESERVE_DATA must be true or false."
}
validate_database_password() {
  [[ "${component_kind}" != "db-option" ]] && return 0
  [[ ${#database_password} -ge 12 ]] || die "Database password must contain at least 12 characters."
  [[ "${database_password}" =~ ^[A-Za-z0-9._@%+=!#?-]+$ ]] ||
    die "Database password contains unsupported characters."
}

check_component_prerequisites() {
  if [[ "${component_id}" == "phpmyadmin" ]]; then
    for command_name in awk base64 chown cp find head install ln readlink rm systemctl tr; do
      require_command "${command_name}"
    done
    phpmyadmin_php_binary="$(phpmyadmin_php_binary_path || true)"
    [[ -n "${phpmyadmin_php_binary}" ]] || die "PHPMA_PHP_MISSING: phpMyAdmin requires PHP to be installed first."
    local php_version php_line
    php_version="$(${phpmyadmin_php_binary} -r 'echo PHP_VERSION;' 2>/dev/null)"
    php_line="${php_version%.*}"
    case "${software_version}" in
      4.4.15.10) [[ "${php_line}" =~ ^(5\.[3-6]|7\.0)$ ]] ||
        die "PHPMA_PHP_VERSION_UNSUPPORTED: phpMyAdmin 4.4.15.10 requires PHP 5.3-5.6 or 7.0." ;;
      5.2.3) [[ "${php_line}" =~ ^(7\.[2-4]|8\.[0-5])$ ]] ||
        die "PHPMA_PHP_VERSION_UNSUPPORTED: phpMyAdmin 5.2.3 requires PHP 7.2-7.4 or 8.0-8.5." ;;
    esac
    phpmyadmin_web_user="$(phpmyadmin_web_user_name || true)"
    [[ -n "${phpmyadmin_web_user}" ]] || die "PHPMA_WEB_USER_MISSING: no supported Web/PHP runtime user exists."
    phpmyadmin_fpm_ready ||
      die "PHPMA_FPM_UNAVAILABLE: no active compatible PHP-FPM service or socket was found."
    phpmyadmin_detect_web_server >/dev/null 2>&1 ||
      die "PHPMA_WEB_SERVER_NOT_FOUND: no supported active Web Server was found."
    [[ "${phpmyadmin_web_server_managed}" == true ]] ||
      die "PHPMA_WEB_SERVER_UNMANAGED: active Web Server is not managed by OneinStack."
    phpmyadmin_web_root="$(phpmyadmin_web_server_root || true)"
    case "${phpmyadmin_web_root}" in
      /data/wwwroot|/data/wwwroot/default) ;;
      *) die "PHPMA_ROUTE_NOT_CONFIGURED: supported Web Server document root must be /data/wwwroot or /data/wwwroot/default; detected ${phpmyadmin_web_root:-unknown}." ;;
    esac
  fi
}
check_host() {
  [[ -r /etc/os-release ]] || die "/etc/os-release is unavailable."
  source /etc/os-release
  if [[ "${component_id}" == "mongodb" ]]; then
    case "${ID:-}:${VERSION_ID:-}" in
      ubuntu:20.04|ubuntu:22.04|ubuntu:24.04|debian:12|rocky:8*|rocky:9*|almalinux:8*|almalinux:9*) ;;
      *) die "MongoDB 8.0.17 is not supported on ${ID:-unknown} ${VERSION_ID:-unknown}." ;;
    esac
  else
    case "${ID:-}:${VERSION_ID:-}" in

      ubuntu:20.04|ubuntu:22.04|ubuntu:24.04|debian:11|debian:12|rocky:8*|rocky:9*|almalinux:8*|almalinux:9*) ;;
      *) die "Unsupported Linux release: ${ID:-unknown} ${VERSION_ID:-unknown}" ;;
    esac
  fi
  case "$(uname -m)" in
    x86_64) ;;
    aarch64|arm64)
      [[ "${component_id}" == "phpmyadmin" ]] || die "This development package currently supports amd64 only." ;;
    *) die "Unsupported host architecture: $(uname -m)" ;;
  esac
  if [[ "${component_id}" == "mongodb" ]] &&
    ! grep -m1 -E '^flags[[:space:]]*:' /proc/cpuinfo | grep -qw avx; then
    die "MongoDB 8.0 requires an AVX-capable CPU; this host does not expose AVX."
  fi
}
cleanup_work() {
  [[ -z "${work_dir}" || ! -d "${work_dir}" ]] || rm -rf -- "${work_dir}"
}
verify_offline_file() {
  local file="$1" relative expected
  [[ "${file}" == "${offline_package_path}"/* && -f "${file}" ]] || return 1
  relative="${file#"${offline_package_path}/"}"
  expected="$(awk -v relative="${relative}" '$2 == relative {print $1; exit}' \
    "${offline_package_path}/files.sha256" 2>/dev/null || true)"
  [[ "${expected}" =~ ^[a-fA-F0-9]{64}$ ]] || return 1
  printf '%s  %s\n' "${expected}" "${file}" | sha256sum --check --status
}
offline_phpmyadmin_archive() {
  local archive
  archive="$(find "${offline_package_path}/artifacts/phpmyadmin/${software_version}" \
    -maxdepth 1 -type f \( -name '*.tar.gz' -o -name '*.tgz' \) -print -quit 2>/dev/null || true)"
  [[ -n "${archive}" ]] ||
    die "PHPMA_OFFLINE_ARTIFACT_MISSING: phpMyAdmin ${software_version} archive is missing."
  verify_offline_file "${archive}" ||
    die "PHPMA_CHECKSUM_MISMATCH: ${archive}"
  printf '%s\n' "${archive}"
}
phpmyadmin_configure() {
  local secret
  if [[ ! -f "${install_dir}/config.inc.php" ]]; then
    [[ -f "${install_dir}/config.sample.inc.php" ]] ||
      die "PHPMA_CONFIG_TEMPLATE_MISSING: verified phpMyAdmin release does not contain config.sample.inc.php."
    cp -- "${install_dir}/config.sample.inc.php" "${install_dir}/config.inc.php"
  fi
  install -d -m 0750 -- "${install_dir}/upload" "${install_dir}/save"
  secret="$(head -c 48 /dev/urandom | base64 | tr -dc 'A-Za-z0-9' | head -c 32)"
  [[ ${#secret} -ge 32 ]] || secret="oneinstack-phpmyadmin-change-this-secret"
  sed -i "s@blowfish_secret.*;@blowfish_secret'] = '${secret}';@" "${install_dir}/config.inc.php"
  sed -i "s@UploadDir.*@UploadDir'] = 'upload';@" "${install_dir}/config.inc.php"
  sed -i "s@SaveDir.*@SaveDir'] = 'save';@" "${install_dir}/config.inc.php"
  sed -i "s@host'].*@host'] = '127.0.0.1';@" "${install_dir}/config.inc.php"
}
install_phpmyadmin_archive() {
  local archive="${1:-${upstream_archive}}" source_dir previous_config candidate
  work_dir="$(mktemp -d "/usr/local/src/oneinstack-${component_id}.XXXXXX")"
  tar -xzf "${archive}" -C "${work_dir}"
  source_dir=""
  while IFS= read -r candidate; do
    [[ -f "${candidate}/index.php" && -f "${candidate}/config.sample.inc.php" ]] || continue
    source_dir="${candidate}"
    break
  done < <(find "${work_dir}" -mindepth 1 -maxdepth 3 -type d -print)
  [[ -n "${source_dir}" ]] ||
    die "PHPMA_OFFLINE_ARTIFACT_MISSING: phpMyAdmin root with index.php and config.sample.inc.php is missing from ${archive}."
  previous_config="${state_dir}/migration/install/config.inc.php"
  rm -rf -- "${install_dir}"
  install -d -m 0755 -- "${install_dir}"
  cp -a -- "${source_dir}/." "${install_dir}/"
  if [[ -f "${previous_config}" ]]; then
    cp -a -- "${previous_config}" "${install_dir}/config.inc.php"
  fi
  phpmyadmin_configure
  normalize_runtime_permissions
}
install_phpmyadmin_offline() {
  upstream_archive="$(offline_phpmyadmin_archive)"
  install_phpmyadmin_archive
}
install_phpmyadmin_online() {
  local filename source_url archive partial source_sha256
  case "${software_version}" in
    4.4.15.10)
      filename="phpMyAdmin-4.4.15.10-all-languages.tar.gz"
      source_sha256="c28ba15b3b95b9d179b312f5c9fcd59a0593a315ddc6f7906f98a74508ffd32d"
      ;;
    5.2.3)
      filename="phpMyAdmin-5.2.3-all-languages.tar.gz"
      source_sha256="12ba1c425fa4071abbd4e7668c9ebdeac0b0755a467a6d6d5026122bb47c102b"
      ;;
    *) die "Unsupported phpMyAdmin software version: ${software_version}" ;;
  esac
  archive="/var/cache/oneinstack/phpmyadmin/${software_version}/${filename}"
  source_url="https://files.phpmyadmin.net/phpMyAdmin/${software_version}/${filename}"
  install -d -m 0750 -- "$(dirname -- "${archive}")"
  if [[ -f "${archive}" ]] &&
    ! printf '%s  %s\n' "${source_sha256}" "${archive}" | sha256sum --check --status; then
    rm -f -- "${archive}"
  fi
  if [[ ! -f "${archive}" ]]; then
    partial="${archive}.part"
    rm -f -- "${partial}"
    curl --proto '=https' --tlsv1.2 --fail --location --retry 3 \
      --connect-timeout 20 --output "${partial}" "${source_url}"
    printf '%s  %s\n' "${source_sha256}" "${partial}" |
      sha256sum --check --status || die "phpMyAdmin ${software_version} checksum mismatch."
    mv -- "${partial}" "${archive}"
  fi
  upstream_archive="${archive}"
  install_phpmyadmin_archive
}
download_upstream() {
  install -d -m 0750 -- "$(dirname -- "${upstream_cache}")"
  install -d -m 0755 -- /usr/local/src
  if [[ "${install_mode}" == "offline" ]]; then
    upstream_archive="${offline_package_path}/artifacts/common/oneinstack-${upstream_commit}.tar.gz"
    [[ -f "${upstream_archive}" ]] ||
      die "PHPMA_OFFLINE_ARTIFACT_MISSING: ${upstream_archive}"
    verify_offline_file "${upstream_archive}" ||
      die "PHPMA_CHECKSUM_MISMATCH: ${upstream_archive}"
  else
    upstream_archive="${upstream_cache}"
  fi
  if [[ "${install_mode}" == "offline" ]]; then
    work_dir="$(mktemp -d "/usr/local/src/oneinstack-${component_id}.XXXXXX")"
    tar -xzf "${upstream_archive}" --strip-components=1 -C "${work_dir}"
    [[ -x "${work_dir}/install.sh" ]] || die "OneinStack installer is missing from the offline archive."
    return 0
  fi
  if [[ -f "${upstream_cache}" ]] &&
    ! printf '%s  %s\n' "${upstream_sha256}" "${upstream_cache}" | sha256sum --check --status; then
    rm -f -- "${upstream_cache}"
  fi
  if [[ ! -f "${upstream_cache}" ]]; then
    local partial="${upstream_cache}.part"
    rm -f -- "${partial}"
    curl --proto '=https' --tlsv1.2 --fail --location --retry 3 \
      --connect-timeout 20 --output "${partial}" "${upstream_url}"
    printf '%s  %s\n' "${upstream_sha256}" "${partial}" |
      sha256sum --check --status || die "OneinStack upstream archive checksum mismatch."
    mv -- "${partial}" "${upstream_cache}"
  fi
  upstream_archive="${upstream_cache}"
  work_dir="$(mktemp -d "/usr/local/src/oneinstack-${component_id}.XXXXXX")"
  tar -xzf "${upstream_archive}" --strip-components=1 -C "${work_dir}"
  [[ -x "${work_dir}/install.sh" ]] || die "OneinStack installer is missing from its archive."
}
patch_upstream_java_installers() {
  [[ "${component_id}" == "java" || "${component_id}" == "tomcat" ]] || return 0
  local script
  for script in "${work_dir}"/include/openjdk-{8,11,17}.sh; do
    [[ -f "${script}" ]] || die "OneinStack Java installer is missing: ${script##*/}"
    # Minimal Debian installations do not include sudo. Component actions
    # already require root, so invoking apt-key directly is both sufficient
    # and necessary for the pinned upstream Java 8 repository setup.
    sed -i 's/ | sudo apt-key add -/ | apt-key add -/' "${script}"
  done
  if grep -R -n -E '\|[[:space:]]+sudo[[:space:]]+apt-key' \
    "${work_dir}"/include/openjdk-{8,11,17}.sh >/dev/null; then
    die "OneinStack Java installer still requires sudo after compatibility patching."
  fi
}
patch_upstream_optional_database_service_actions() {
  case "${component_id}" in
    nginx|tengine|openresty|caddy|apache) ;;
    *) return 0 ;;
  esac
  local target
  for target in "${work_dir}/install.sh" "${work_dir}"/include/*.sh; do
    [[ -f "${target}" ]] || continue
    sed -i \
      -e 's@systemctl start mysqld.service@systemctl start mysqld.service 2>/dev/null || true@g' \
      -e 's@systemctl restart mysqld.service@systemctl restart mysqld.service 2>/dev/null || true@g' \
      -e 's@systemctl start mysql.service@systemctl start mysql.service 2>/dev/null || true@g' \
      -e 's@systemctl restart mysql.service@systemctl restart mysql.service 2>/dev/null || true@g' \
      -e 's@service mysqld start@service mysqld start >/dev/null 2>&1 || true@g' \
      -e 's@service mysqld restart@service mysqld restart >/dev/null 2>&1 || true@g' \
      -e 's@service mysql start@service mysql start >/dev/null 2>&1 || true@g' \
      -e 's@service mysql restart@service mysql restart >/dev/null 2>&1 || true@g' \
      "${target}"
  done
}
patch_upstream_caddy_service_actions() {
  [[ "${component_id}" == "caddy" ]] || return 0
  local script="${work_dir}/include/caddy.sh"
  [[ -f "${script}" ]] || die "OneinStack Caddy installer is missing."
  # Caddy may be installed alongside another web server. Center controls
  # service activation, so an occupied HTTP/HTTPS port must not make the
  # package installation itself fail.
  sed -i \
    -e 's@^[[:space:]]*systemctl enable caddy[[:space:]]*$@  : # Center manages the Caddy service state@g' \
    -e 's@^[[:space:]]*systemctl start caddy[[:space:]]*$@  : # Center manages the Caddy service state@g' \
    "${script}"
  if grep -Eq '^[[:space:]]*systemctl (enable|start) caddy[[:space:]]*$' "${script}"; then
    die "OneinStack Caddy service actions were not isolated from package installation."
  fi
}
write_managed_web_service_unit() {
  [[ -n "${service_name}" ]] || return 0
  install -d -m 0755 -- /etc/systemd/system
	case "${component_id}" in
	    nginx|tengine)
      cat >"/etc/systemd/system/${service_name}.service" <<EOF
[Unit]
Description=${component_name}
After=network-online.target
Wants=network-online.target
[Service]
Type=simple
ExecStartPre=${install_dir}/sbin/nginx -t -q -c ${install_dir}/conf/nginx.conf
ExecStart=${install_dir}/sbin/nginx -c ${install_dir}/conf/nginx.conf -g 'daemon off;'
ExecReload=${install_dir}/sbin/nginx -c ${install_dir}/conf/nginx.conf -s reload
KillSignal=SIGQUIT
TimeoutStartSec=30s
TimeoutStopSec=30s
PrivateTmp=true
LimitNOFILE=65535
[Install]
WantedBy=multi-user.target
EOF
      ;;
    openresty)
      cat >"/etc/systemd/system/${service_name}.service" <<EOF
[Unit]
Description=${component_name}
After=network-online.target
Wants=network-online.target
[Service]
Type=simple
ExecStartPre=${install_dir}/nginx/sbin/nginx -t -q -c ${install_dir}/nginx/conf/nginx.conf
ExecStart=${install_dir}/nginx/sbin/nginx -c ${install_dir}/nginx/conf/nginx.conf -g 'daemon off;'
ExecReload=${install_dir}/nginx/sbin/nginx -c ${install_dir}/nginx/conf/nginx.conf -s reload
KillSignal=SIGQUIT
TimeoutStartSec=30s
TimeoutStopSec=30s
PrivateTmp=true
LimitNOFILE=65535
[Install]
WantedBy=multi-user.target
EOF
      ;;
	    apache)
	      cat >"/etc/systemd/system/${service_name}.service" <<EOF
[Unit]
Description=${component_name}
After=network-online.target
Wants=network-online.target
[Service]
Type=simple
ExecStartPre=${install_dir}/bin/httpd -t
ExecStart=${install_dir}/bin/httpd -DFOREGROUND
ExecReload=${install_dir}/bin/httpd -k graceful
ExecStop=/bin/kill -TERM \$MAINPID
TimeoutStartSec=30s
TimeoutStopSec=30s
PrivateTmp=true
LimitNOFILE=65535
[Install]
WantedBy=multi-user.target
EOF
	      ;;
	    caddy)
	      cat >"/etc/systemd/system/${service_name}.service" <<EOF
[Unit]
Description=${component_name}
Documentation=https://caddyserver.com/docs/
After=network.target network-online.target
Wants=network-online.target
[Service]
Type=notify
User=caddy
Group=caddy
ExecStart=${install_dir}/bin/caddy run --environ --config ${install_dir}/conf/Caddyfile
ExecReload=${install_dir}/bin/caddy reload --config ${install_dir}/conf/Caddyfile --force
ExecStop=/bin/kill -TERM \$MAINPID
TimeoutStopSec=5s
LimitNOFILE=1048576
PrivateTmp=true
ProtectSystem=full
AmbientCapabilities=CAP_NET_ADMIN CAP_NET_BIND_SERVICE
[Install]
WantedBy=multi-user.target
EOF
	      ;;
	    *) return 0 ;;
	  esac
	chmod 0644 "/etc/systemd/system/${service_name}.service"
  systemctl daemon-reload
}
prepare_web_service_unit() {
  case "${component_id}" in
    nginx|tengine|openresty|caddy|apache) ;;
    *) return 0 ;;
  esac

  if [[ "${component_id}" == "caddy" ]]; then
    write_managed_web_service_unit
    return 0
  fi

  if [[ -f "/etc/systemd/system/${service_name}.service" ]]; then
    write_managed_web_service_unit
    return 0
  fi
  service_unit_ready && return 0
  migrate_legacy_web_service || true
  if [[ -f "/etc/systemd/system/${service_name}.service" ]]; then
    write_managed_web_service_unit
    return 0
  fi
  service_unit_ready && return 0
  write_managed_web_service_unit
}
prepare_verified_source_override() {
  local filename source_url source_sha256 partial
  case "${component_id}:${software_version}" in
    nginx:1.31.0)
      filename="nginx-1.31.0.tar.gz"
      source_url="https://nginx.org/download/${filename}"
      source_sha256="6d5b00d45393af2e4e7c52a442d2a198f0ccbc7678ed062a46f403edd833ebaa"
      ;;
    apache:2.4.71)
      filename="nghttp2-1.68.1.tar.gz"
      source_url="https://github.com/nghttp2/nghttp2/releases/download/v1.68.1/${filename}"
      source_sha256="ceb434c1f9dfe2a9d305b6b797786fb9227484dfa88508d14ca1c50263db55d3"
      ;;
    postgresql:18.1)
      stage_verified_source postgresql-18.1.tar.gz \
        https://ftp.postgresql.org/pub/source/v18.1/postgresql-18.1.tar.gz \
        b0f18c2d6973d2aa023cfc77feda787d7bbe9c31a3977d0f04ac29885fb98ec4
      return 0
      ;;
    mariadb:10.11)
      filename="mariadb-10.11.15-linux-systemd-x86_64.tar.gz"
      stage_verified_source "${filename}" \
        "https://archive.mariadb.org/mariadb-10.11.15/bintar-linux-systemd-x86_64/${filename}" \
        50024a672742cb5957e98b801b0a6f7a39cec22c76ed1bef3193acbccadeded8
      md5sum "${work_dir}/src/${filename}" >"${work_dir}/src/${filename}.md5"
      return 0
      ;;
    *) return 0 ;;
  esac
  install -d -m 0755 -- "${work_dir}/src"
  if [[ -f "${work_dir}/src/${filename}" ]] &&
    printf '%s  %s\n' "${source_sha256}" "${work_dir}/src/${filename}" |
      sha256sum --check --status; then
    return 0
  fi
  partial="${work_dir}/src/${filename}.part"
  rm -f -- "${partial}" "${work_dir}/src/${filename}"
  curl --proto '=https' --tlsv1.2 --fail --location --retry 3 \
    --connect-timeout 20 --output "${partial}" "${source_url}"
  printf '%s  %s\n' "${source_sha256}" "${partial}" |
    sha256sum --check --status || die "${filename} checksum mismatch."
  mv -- "${partial}" "${work_dir}/src/${filename}"
}
stage_verified_source() {
  local filename="$1" source_url="$2" source_sha256="$3"
  local source_cache partial
  source_cache="/var/cache/oneinstack/sources/${component_id}/${filename}"
  install -d -m 0750 -- "$(dirname -- "${source_cache}")"
  install -d -m 0755 -- "${work_dir}/src"
  if [[ -f "${source_cache}" ]] &&
    ! printf '%s  %s\n' "${source_sha256}" "${source_cache}" |
      sha256sum --check --status; then
    rm -f -- "${source_cache}"
  fi
  if [[ ! -f "${source_cache}" ]]; then
    partial="${source_cache}.part"
    rm -f -- "${partial}"
    curl --proto '=https' --tlsv1.2 --fail --location --retry 3 --connect-timeout 20 \
      --output "${partial}" "${source_url}"
    printf '%s  %s\n' "${source_sha256}" "${partial}" |
      sha256sum --check --status || die "${filename} checksum mismatch."
    mv -- "${partial}" "${source_cache}"
  fi
  install -m 0644 -- "${source_cache}" "${work_dir}/src/${filename}"
}
prepare_php_sources() {
  [[ "${component_id}" == "php" ]] || return 0
  stage_verified_source libiconv-1.17.tar.gz \
    https://ftp.gnu.org/pub/gnu/libiconv/libiconv-1.17.tar.gz \
    8f74213b56238c85a50a5329f77e06198771e70dd9a739779f4c02f65d971313
  stage_verified_source curl-8.17.0.tar.gz \
    https://curl.se/download/curl-8.17.0.tar.gz \
    e8e74cdeefe5fb78b3ae6e90cd542babf788fa9480029cfcee6fd9ced42b7910
  stage_verified_source mhash-0.9.9.9.tar.gz \
    'https://sourceforge.net/projects/mhash/files/mhash/0.9.9.9/mhash-0.9.9.9.tar.gz/download?use_mirror=pilotfiber' \
    3dcad09a63b6f1f634e64168dd398e9feb9925560f9b671ce52283a79604d13e
  stage_verified_source libmcrypt-2.5.8.tar.gz \
    'https://sourceforge.net/projects/mcrypt/files/Libmcrypt/2.5.8/libmcrypt-2.5.8.tar.gz/download?use_mirror=pilotfiber' \
    e4eb6c074bbab168ac47b947c195ff8cef9d51a211cdd18ca9c9ef34d27a373e
  stage_verified_source mcrypt-2.6.8.tar.gz \
    'https://sourceforge.net/projects/mcrypt/files/MCrypt/2.6.8/mcrypt-2.6.8.tar.gz/download?use_mirror=pilotfiber' \
    5145aa844e54cca89ddab6fb7dd9e5952811d8d787c4f4bf27eb261e6c182098
  stage_verified_source freetype-2.10.1.tar.gz \
    'https://sourceforge.net/projects/freetype/files/freetype2/2.10.1/freetype-2.10.1.tar.gz/download?use_mirror=pilotfiber' \
    3a60d391fd579440561bf0e7f31af2222bc610ad6ce4d9d7bd2165bca8669110
  case "${software_version}" in
    8.3)
      stage_verified_source php-8.3.29.tar.gz \
        https://www.php.net/distributions/php-8.3.29.tar.gz \
        8565fa8733c640b60da5ab4944bf2d4081f859915b39e29b3af26cf23443ed97
      stage_verified_source argon2-20171227.tar.gz \
        https://github.com/P-H-C/phc-winner-argon2/archive/refs/tags/20171227.tar.gz \
        eaea0172c1f4ee4550d1b6c9ce01aab8d1ab66b4207776aa67991eb5872fdcd8
      stage_verified_source libsodium-1.0.22.tar.gz \
        https://download.libsodium.org/libsodium/releases/libsodium-1.0.22.tar.gz \
        9e4285c7a419e82dedb0be63a72eea357d6943bc3e28e6735bf600dd4883feaf
      stage_verified_source libzip-1.11.4.tar.gz \
        https://github.com/nih-at/libzip/releases/download/v1.11.4/libzip-1.11.4.tar.gz \
        82e9f2f2421f9d7c2466bbc3173cd09595a88ea37db0d559a9d0a2dc60dc722e
      sed -i \
        -e 's@pushd argon2-${argon2_ver}@pushd phc-winner-argon2-${argon2_ver}@' \
        -e 's@rm -rf argon2-${argon2_ver}@rm -rf phc-winner-argon2-${argon2_ver}@' \
        "${work_dir}"/include/php-*.sh
      ;;
  esac
}
prepare_mongodb_sources() {
  [[ "${component_id}" == "mongodb" ]] || return 0
  local distribution mongo_official source_url source_sha256
  local mongo_expected="mongodb-linux-x86_64-8.0.17.tgz"
  local repack_dir extracted_dir
  distribution="$(. /etc/os-release && printf '%s:%s' "${ID:-}" "${VERSION_ID:-}")"
  case "${distribution}" in
    ubuntu:20.04)
      mongo_official="mongodb-linux-x86_64-ubuntu2004-8.0.17.tgz"
      source_sha256="b90f31da88ba94ad20b7a18801a6abd85b7f31bf42677e11b53ec5f82cd5dedf"
      ;;
    ubuntu:22.04)
      mongo_official="mongodb-linux-x86_64-ubuntu2204-8.0.17.tgz"
      source_sha256="4372a8e503a61814c565d4ccbc5f6765787944772e8969c13ba96c99cca11f75"
      ;;
    ubuntu:24.04)
      mongo_official="mongodb-linux-x86_64-ubuntu2404-8.0.17.tgz"
      source_sha256="fe7bccea2ac1eed16867e9ae5a60481455ee30796f285fe67d0d02a6c2abbdda"
      ;;
    debian:12)
      mongo_official="mongodb-linux-x86_64-debian12-8.0.17.tgz"
      source_sha256="b774ed64ec13732d25cd8c937bcd221ceadd0c746371f2279aa63aa492c1d0d0"
      ;;
    rocky:8*|rocky:9*|almalinux:8*|almalinux:9*)
      mongo_official="mongodb-linux-x86_64-rhel8-8.0.17.tgz"
      source_sha256="c8986f6fc001d456bd2160c2e96d24201599627eb5832f49d95673779a2768cf"
      ;;
    *) die "MongoDB 8.0.17 has no verified binary for ${distribution}." ;;
  esac
  source_url="https://fastdl.mongodb.org/linux/${mongo_official}"
  stage_verified_source "${mongo_official}" "${source_url}" "${source_sha256}"
  stage_verified_source mongosh-2.3.1-linux-x64.tgz \
    https://downloads.mongodb.com/compass/mongosh-2.3.1-linux-x64.tgz \
    f1fefacf0b5b1f2fca966200478fee1e278be2619df5e2605cbc0f24dd179a1a
  repack_dir="$(mktemp -d "${work_dir}/src/mongodb-repack.XXXXXX")"
  tar -xzf "${work_dir}/src/${mongo_official}" -C "${repack_dir}"
  extracted_dir="${repack_dir}/${mongo_official%.tgz}"
  [[ -d "${extracted_dir}" ]] || die "Unexpected MongoDB archive layout."
  mv -- "${extracted_dir}" "${repack_dir}/${mongo_expected%.tgz}"
  tar -czf "${work_dir}/src/${mongo_expected}" -C "${repack_dir}" "${mongo_expected%.tgz}"
  md5sum "${work_dir}/src/${mongo_expected}" |
    awk '{print $1 "  '"${mongo_expected}"'"}' >"${work_dir}/src/${mongo_expected}.md5"
  rm -rf -- "${repack_dir}"
}
patch_mongodb_installer() {
  [[ "${component_id}" == "mongodb" ]] || return 0
  local installer="${work_dir}/include/mongodb.sh"
  [[ -f "${installer}" ]] || die "OneinStack MongoDB installer is missing."
  # MongoDB 6.1 removed storage.journal.enabled. The pinned upstream script
  # still writes that option, which makes MongoDB 8.0 reject mongod.conf.
  sed -i '/^[[:space:]]*journal:[[:space:]]*$/,+1d' "${installer}"
  if grep -Eq '^[[:space:]]*journal:[[:space:]]*$' "${installer}"; then
    die "MongoDB installer still contains the removed storage.journal option."
  fi
  # Make the config readable before the upstream script's first start. If
  # this is delayed until after the script returns, MongoDB user creation can
  # be skipped while the upstream script still prints success.
  sed -i \
    's@^[[:space:]]*systemctl start mongod$@  chown root:mongod /etc/mongod.conf\n  chmod 0640 /etc/mongod.conf\n  systemctl start mongod@' \
    "${installer}"
  grep -Fq 'chown root:mongod /etc/mongod.conf' "${installer}" ||
    die "MongoDB installer config permission fix could not be applied."
}
mongodb_service_diagnostics() {
  [[ "${component_id}" == "mongodb" ]] || return 0
  {
    printf 'MongoDB service diagnostics:\n'
    systemctl status "${service_name}.service" --no-pager --full 2>&1 || true
    journalctl -u "${service_name}.service" -n 80 --no-pager 2>&1 || true
    if [[ -f "${data_dir}/mongod.log" ]]; then
      printf '\nLast MongoDB log entries:\n'
      tail -n 80 -- "${data_dir}/mongod.log" 2>&1 || true
    fi
  } >&2
}
prepare_tomcat_runtime() {
  [[ "${component_id}" == "tomcat" ]] || return 0
  local family filename source_url source_sha256 source_cache partial
  if command -v apt-get >/dev/null 2>&1; then
    emit_progress 22 refresh_packages "Refreshing operating-system package metadata"
    apt-get update
    DEBIAN_FRONTEND=noninteractive apt-get install -y -- libssl-dev
  fi
  if [[ ! -d /usr/local/openssl && -d /usr/include/openssl ]]; then
    sed -i 's@^openssl_install_dir=.*@openssl_install_dir=/usr@' "${work_dir}/options.conf"
  fi
  sed -i \
    's@if \[ -e "${apr_install_dir}/lib/libtcnative-1.la" \]; then@if [ -e "${apr_install_dir}/lib/libtcnative-1.la" -o -e "${apr_install_dir}/lib/libtcnative-2.la" ]; then@' \
    "${work_dir}"/include/tomcat-*.sh
  case "${software_version}" in
    7.0.109) family=7; source_sha256=ebfeb051e6da24bce583a4105439bfdafefdc7c5bdd642db2ab07e056211cb31 ;;
    8.5.96) family=8; source_sha256=0307cfb85e58a2ff3d033d464bdc01f03fd5452618b17baf64368b1e6b02e886 ;;
    9.0.113) family=9; source_sha256=790db2b8092b7954dec2afc6af71a7bbb6c67998198516dd6a9f865661b5d2a7 ;;
    10.1.50) family=10; source_sha256=f74f9f1a7ac2cf6eeede2c50f45088d9c3e55f77d5777f9f7033ed3d43ef529c ;;
    11.0.15) family=11; source_sha256=c515a0edb273846b4d7926fa8175aaa46905f45d5e2af588e01783e35a89a69c ;;
    *) die "Unsupported ${component_name} software version: ${software_version}" ;;
  esac
  filename="apache-tomcat-${software_version}.tar.gz"
  source_url="https://archive.apache.org/dist/tomcat/tomcat-${family}/v${software_version}/bin/${filename}"
  source_cache="/var/cache/oneinstack/sources/tomcat/${filename}"
  install -d -m 0750 -- "$(dirname -- "${source_cache}")"
  install -d -m 0755 -- "${work_dir}/src"
  if [[ -f "${source_cache}" ]] &&
    ! printf '%s  %s\n' "${source_sha256}" "${source_cache}" |
      sha256sum --check --status; then
    rm -f -- "${source_cache}"
  fi
  if [[ ! -f "${source_cache}" ]]; then
    partial="${source_cache}.part"
    rm -f -- "${partial}"
    curl --proto '=https' --tlsv1.2 --fail --location --retry 3 --connect-timeout 20 \
      --output "${partial}" "${source_url}"
    printf '%s  %s\n' "${source_sha256}" "${partial}" |
      sha256sum --check --status || die "${filename} checksum mismatch."
    mv -- "${partial}" "${source_cache}"
  fi
  install -m 0644 -- "${source_cache}" "${work_dir}/src/${filename}"
}
java_package_for_version() {
  local distribution
  distribution="$(. /etc/os-release && printf '%s' "${ID:-}")"
  case "${distribution}:${software_version}" in
    ubuntu:8|ubuntu:11|ubuntu:17)
      printf 'apt:openjdk-%s-jdk\n' "${software_version}"
      ;;
    debian:8) printf '%s\n' apt:temurin-8-jdk ;;
    debian:11|debian:17)
      printf 'apt:openjdk-%s-jdk\n' "${software_version}"
      ;;
    rocky:8|almalinux:8) printf '%s\n' rpm:java-1.8.0-openjdk-devel ;;
    rocky:11|almalinux:11) printf '%s\n' rpm:java-11-openjdk-devel ;;
    rocky:17|almalinux:17) printf '%s\n' rpm:java-17-openjdk-devel ;;
    ubuntu:18|debian:18|rocky:18|almalinux:18) printf '%s\n' direct ;;
    *) die "Unsupported ${component_name} software version: ${software_version}" ;;
  esac
}
java_home_for_version() {
  local candidate
  case "${software_version}" in
    8|11|17)
      for candidate in "/usr/lib/jvm/java-${software_version}-openjdk-amd64" \
        "/usr/lib/jvm/java-${software_version}-openjdk" \
        "/usr/lib/jvm/temurin-${software_version}-jdk-amd64" \
        "/usr/lib/jvm/temurin-${software_version}-jdk" \
        /usr/lib/jvm/java-${software_version}-openjdk-* \
        /usr/lib/jvm/temurin-${software_version}-jdk-*; do
        [[ -x "${candidate}/bin/java" ]] && { printf '%s\n' "${candidate}"; return 0; }
      done
      if [[ "${software_version}" == "8" ]]; then
        for candidate in /usr/lib/jvm/java-1.8.0-openjdk-*; do
          [[ -x "${candidate}/bin/java" ]] && { printf '%s\n' "${candidate}"; return 0; }
        done
      fi
      ;;
    18)
      candidate=/usr/lib/jvm/java-18-openjdk-amd64
      [[ -x "${candidate}/bin/java" ]] && { printf '%s\n' "${candidate}"; return 0; }
      ;;
  esac
  return 1
}
prepare_java_runtime() {
  [[ "${component_id}" == "java" ]] || return 0
  local owner manager package archive partial extracted
  owner="$(java_package_for_version)"
  manager="${owner%%:*}"
  package="${owner#*:}"
  install -d -m 0750 -- "${state_dir}"
  if [[ "${manager}" == "direct" ]]; then
    if java_home_for_version >/dev/null 2>&1; then
      printf '%s\n' preexisting >"${state_dir}/java-runtime-owner"
      return 0
    fi
    archive=/var/cache/oneinstack/java/OpenJDK18U-jdk_x64_linux_hotspot_18.0.2.1_1.tar.gz
    install -d -m 0750 -- "$(dirname -- "${archive}")"
    install -d -m 0755 -- /usr/lib/jvm
    if [[ -f "${archive}" ]] &&
      ! printf '%s  %s\n' 7d6beba8cfc0a8347f278f7414351191a95a707d46b6586e9a786f2669af0f8b "${archive}" |
        sha256sum --check --status; then
      rm -f -- "${archive}"
    fi
    if [[ ! -f "${archive}" ]]; then
      partial="${archive}.part"
      rm -f -- "${partial}"
      curl --proto '=https' --tlsv1.2 --fail --location --retry 3 --connect-timeout 20 \
        --output "${partial}" \
        'https://github.com/adoptium/temurin18-binaries/releases/download/jdk-18.0.2.1%2B1/OpenJDK18U-jdk_x64_linux_hotspot_18.0.2.1_1.tar.gz'
      printf '%s  %s\n' 7d6beba8cfc0a8347f278f7414351191a95a707d46b6586e9a786f2669af0f8b "${partial}" |
        sha256sum --check --status || die "Eclipse Temurin Java 18 checksum mismatch."
      mv -- "${partial}" "${archive}"
    fi
    extracted="$(mktemp -d /usr/lib/jvm/.java18.XXXXXX)"
    tar -xzf "${archive}" --strip-components=1 -C "${extracted}"
    [[ -x "${extracted}/bin/java" ]] || die "Eclipse Temurin Java 18 archive is invalid."
    mv -- "${extracted}" /usr/lib/jvm/java-18-openjdk-amd64
    printf '%s\n' direct:/usr/lib/jvm/java-18-openjdk-amd64 >"${state_dir}/java-runtime-owner"
    return 0
  fi
  case "${manager}" in
    apt)
      if dpkg-query -W -f='${Status}' "${package}" 2>/dev/null |
        grep -q 'install ok installed'; then
        printf '%s\n' preexisting >"${state_dir}/java-runtime-owner"
      else
        printf 'apt:%s\n' "${package}" >"${state_dir}/java-runtime-owner"
      fi
      emit_progress 22 refresh_packages "Refreshing operating-system package metadata"
      apt-get update
      ;;
    rpm)
      if rpm -q "${package}" >/dev/null 2>&1; then
        printf '%s\n' preexisting >"${state_dir}/java-runtime-owner"
      else
        printf 'rpm:%s\n' "${package}" >"${state_dir}/java-runtime-owner"
      fi
      ;;
    *) die "Unsupported Java package manager: ${manager}" ;;
  esac
}
configure_java_runtime() {
  [[ "${component_id}" == "java" ]] || return 0
  local java_home binary priority
  java_home="$(java_home_for_version)" || die "Installed Java ${software_version} runtime was not found."
  priority="$((1000 + software_version))"
  for binary in java javac jar javadoc; do
    [[ -x "${java_home}/bin/${binary}" ]] || continue
    update-alternatives --install "/usr/bin/${binary}" "${binary}" "${java_home}/bin/${binary}" "${priority}"
    update-alternatives --set "${binary}" "${java_home}/bin/${binary}"
  done
  cat > /etc/profile.d/openjdk.sh <<EOF
export JAVA_HOME=${java_home}
export CLASSPATH=\$JAVA_HOME/lib/tools.jar:\$JAVA_HOME/lib/dt.jar:\$JAVA_HOME/lib
export PATH=\$JAVA_HOME/bin:\$PATH
EOF
  chmod 0644 /etc/profile.d/openjdk.sh
}
remove_managed_java_runtime() {
  [[ "${component_id}" == "java" ]] || return 0
  local owner package java_home binary
  owner="$(cat "${state_dir}/java-runtime-owner" 2>/dev/null || true)"
  java_home="$(java_home_for_version 2>/dev/null || true)"
  if [[ -n "${java_home}" ]]; then
    for binary in java javac jar javadoc; do
      [[ -x "${java_home}/bin/${binary}" ]] || continue
      update-alternatives --remove "${binary}" "${java_home}/bin/${binary}" 2>/dev/null || true
    done
  fi
  case "${owner}" in
    apt:openjdk-*-jdk|apt:temurin-*-jdk)
      package="${owner#apt:}"
      DEBIAN_FRONTEND=noninteractive apt-get purge -y -- "${package}"
      ;;
    rpm:java-*-openjdk-devel)
      package="${owner#rpm:}"
      if command -v dnf >/dev/null 2>&1; then
        dnf remove -y -- "${package}"
      else
        yum remove -y -- "${package}"
      fi
      ;;
    direct:/usr/lib/jvm/java-18-openjdk-amd64)
      rm -rf -- /usr/lib/jvm/java-18-openjdk-amd64
      ;;
  esac
  rm -f -- /etc/profile.d/openjdk.sh "${state_dir}/java-runtime-owner"
  if [[ -f /etc/profile ]]; then
    sed -i \
      -e '\|^export JAVA_HOME=/usr/lib/jvm/java-18-openjdk-amd64$|d' \
      -e '\|^export CLASSPATH=.*JAVA_HOME.*$|d' \
      -e '\|^export PATH=.*JAVA_HOME.*/bin:|d' \
      /etc/profile
  fi
}
install_arguments() {
  local option
  option="$(option_for_version)"
  case "${component_kind}" in
    nginx-option) printf '%s\n' --nginx_option "${option}" ;;
    apache) printf '%s\n' --apache --apache_mode_option 1 --apache_mpm_option 1 ;;
    php-option) printf '%s\n' --php_option "${option}" ;;
    jdk-option) printf '%s\n' --jdk_option "${option}" ;;
    tomcat-option)
      local jdk_option=1
      case "${software_version}" in
        11.*|10.*|9.*) jdk_option=3 ;;
      esac
      printf '%s\n' --tomcat_option "${option}" --jdk_option "${jdk_option}"
      ;;
    db-option) printf '%s\n' --db_option "${option}" --dbinstallmethod 1 ;;
    nodejs) printf '%s\n' --nodejs ;;
    pureftpd) printf '%s\n' --pureftpd ;;
    phpmyadmin) printf '%s\n' --phpmyadmin ;;
    memcached) printf '%s\n' --memcached ;;
    redis) printf '%s\n' --redis ;;
    *) die "Unsupported installer adapter kind: ${component_kind}" ;;
  esac
}
patch_database_secret_transport() {
  [[ "${component_kind}" == "db-option" ]] || return 0
  export ONEINSTACK_DATABASE_PASSWORD="${database_password}"
  sed -i \
    's@^dbrootpwd=.*@dbrootpwd="${ONEINSTACK_DATABASE_PASSWORD}"@;
     s@^dbpostgrespwd=.*@dbpostgrespwd="${ONEINSTACK_DATABASE_PASSWORD}"@;
     s@^dbmongopwd=.*@dbmongopwd="${ONEINSTACK_DATABASE_PASSWORD}"@' \
    "${work_dir}/install.sh"
}
secure_database_network() {
  case "${component_id}" in
    postgresql)
      if [[ -f "${data_dir}/postgresql.conf" ]]; then
        sed -i "s@^[#[:space:]]*listen_addresses.*@listen_addresses = '127.0.0.1'@" \
          "${data_dir}/postgresql.conf"
        systemctl restart postgresql.service
      fi
      ;;
    mongodb)
      if [[ -f /etc/mongod.conf ]]; then
        sed -i 's@^[[:space:]]*bindIp:.*@  bindIp: 127.0.0.1@' /etc/mongod.conf
        if ! systemctl restart mongod.service; then
          mongodb_service_diagnostics
          die "MongoDB service restart failed."
        fi
      fi
      ;;
  esac
}
tomcat_ready() {
  pgrep -f "${install_dir}/bin/bootstrap.jar" >/dev/null 2>&1 &&
    curl --silent --show-error --output /dev/null --max-time 2 http://127.0.0.1:8080/
}
configure_caddy_runtime() {
  [[ "${component_id}" == "caddy" ]] || return 0
  local caddyfile="${install_dir}/conf/Caddyfile"
  local fpm_socket="${PHP_FPM_SOCKET:-/dev/shm/php-cgi.sock}"

  # Enable PHP-FPM forwarding when the upstream template still carries the
  # commented placeholder, so PHP applications (phpMyAdmin, etc.) are not
  # served as raw file downloads. Never overwrite an active user setting.
  if [[ -f "${caddyfile}" ]] &&
    ! grep -Eq '^[[:space:]]*php_fastcgi([[:space:]]|$)' "${caddyfile}" &&
    grep -Eq '^[[:space:]]*#[[:space:]]*php_fastcgi' "${caddyfile}" &&
    { [[ -x /usr/local/php/sbin/php-fpm ]] || [[ -S "${fpm_socket}" ]]; }; then
    local tab=$'\t'
    sed -i "s@^[[:space:]]*#[[:space:]]*php_fastcgi.*@${tab}php_fastcgi unix/${fpm_socket}@" \
      "${caddyfile}"
    grep -Eq "^[[:space:]]*php_fastcgi[[:space:]]+unix/${fpm_socket}" "${caddyfile}" ||
      die "Caddy PHP-FPM forwarding could not be enabled in ${caddyfile}"
  fi

  # Caddy runs as its own system user while OneinStack web logs live in a
  # shared www-owned directory. Grant the caddy user write access so a
  # Caddyfile log directive cannot make the service fail to start.
  if getent group www >/dev/null 2>&1; then
    usermod -a -G www caddy 2>/dev/null || true
    install -d -m 0770 -o www -g www -- /data/wwwlogs 2>/dev/null || true
    chmod 0770 /data/wwwlogs 2>/dev/null || true
  fi
}
normalize_runtime_permissions() {
  case "${component_id}" in
    java)
      configure_java_runtime
      ;;
    tomcat)
      chmod 0755 /usr/lib/jvm
      sed -i \
        's@org.apache.coyote.http11.Http11AprProtocol@org.apache.coyote.http11.Http11NioProtocol@g' \
        "${install_dir}/conf/server.xml"
      systemctl daemon-reload
      systemctl reset-failed "${service_name}.service" 2>/dev/null || true
      systemctl restart "${service_name}.service"
      for _ in $(seq 1 30); do
        tomcat_ready && break
        sleep 1
      done
      tomcat_ready || die "Tomcat process started but HTTP port 8080 did not become ready."
      ;;
    caddy)
      getent group caddy >/dev/null 2>&1 || groupadd --system caddy
      if ! id caddy >/dev/null 2>&1; then
        useradd --system --gid caddy --home-dir /var/lib/caddy \
          --create-home --shell /usr/sbin/nologin caddy
      fi
      install -d -o caddy -g caddy -m 0750 -- /var/lib/caddy
      chmod 0755 "${install_dir}" "${install_dir}/bin" "${install_dir}/conf"
      find "${install_dir}/bin" -maxdepth 1 -type f -exec chmod 0755 {} +
      find "${install_dir}/conf" -type d -exec chmod 0755 {} +
      find "${install_dir}/conf" -type f -exec chmod 0644 {} +
      configure_caddy_runtime
      systemctl daemon-reload
      ;;
    mongodb)
      id mongod >/dev/null 2>&1 || die "MongoDB service user mongod is missing."
      [[ -f /etc/mongod.conf ]] || die "MongoDB configuration file /etc/mongod.conf is missing."
      # The upstream installer creates mongod.conf under root's umask, while
      # the systemd unit runs mongod as the mongod user.
      chown root:mongod /etc/mongod.conf
      chmod 0640 /etc/mongod.conf
      install -d -o mongod -g mongod -m 0750 -- "${data_dir}"
      chown -R mongod:mongod -- "${data_dir}"
      systemctl daemon-reload
      ;;
    redis)
      # The package wrapper uses umask 027. OneinStack copies the Redis
      # executables as root without an explicit mode, which can leave them
      # inaccessible to the redis systemd user.
      chmod 0755 "${install_dir}" "${install_dir}/bin"
      find "${install_dir}/bin" -maxdepth 1 -type f -exec chmod 0755 {} +
      install -d -o redis -g redis -m 0750 -- "${data_dir}"
      if grep -Eq '^[[:space:]]*dir[[:space:]]+' "${install_dir}/etc/redis.conf"; then
        sed -i -E "s|^[[:space:]]*dir[[:space:]].*|dir ${data_dir}|" \
          "${install_dir}/etc/redis.conf"
      else
        printf '\ndir %s\n' "${data_dir}" >>"${install_dir}/etc/redis.conf"
      fi
      chown redis:redis "${install_dir}/etc/redis.conf"
      chmod 0640 "${install_dir}/etc/redis.conf"
      systemctl daemon-reload
      systemctl reset-failed "${service_name}.service" 2>/dev/null || true
      systemctl restart "${service_name}.service"
      ;;
  esac
}
preserve_component_data() {
  case "${component_id}" in
    redis)
      [[ "${preserve_data}" == "true" && -d "${install_dir}/var" ]] || return 0
      install -d -o redis -g redis -m 0750 -- "${data_dir}"
      cp -a -- "${install_dir}/var/." "${data_dir}/"
      chown -R redis:redis "${data_dir}"
      ;;
  esac
}
remove_component_symlinks() {
  local binary link target
  case "${component_id}" in
    phpmyadmin)
      for link in /data/wwwroot/default/phpMyAdmin /data/wwwroot/default/phpmyadmin /data/wwwroot/phpmyadmin; do
        [[ -L "${link}" ]] || continue
        target="$(readlink -- "${link}" 2>/dev/null || true)"
        [[ "${target}" == "${install_dir}" ]] && rm -f -- "${link}"
      done
      ;;
    redis)
      for binary in redis-benchmark redis-check-aof redis-check-rdb redis-cli redis-sentinel redis-server; do
        link="/usr/local/bin/${binary}"
        [[ -L "${link}" ]] || continue
        target="$(readlink -- "${link}" 2>/dev/null || true)"
        [[ "${target}" == "${install_dir}/bin/${binary}" ]] && rm -f -- "${link}"
      done
      ;;
  esac
}
component_version() {
  local output=""
  case "${component_id}" in
    nginx) [[ -x "${install_dir}/sbin/nginx" ]] || return 1; output="$("${install_dir}/sbin/nginx" -v 2>&1)" ;;
    tengine) [[ -x "${install_dir}/sbin/nginx" ]] || return 1; output="$("${install_dir}/sbin/nginx" -v 2>&1)" ;;
    openresty) [[ -x "${install_dir}/nginx/sbin/nginx" ]] || return 1; output="$("${install_dir}/nginx/sbin/nginx" -v 2>&1)" ;;
    caddy) [[ -x "${install_dir}/bin/caddy" ]] || return 1; output="$("${install_dir}/bin/caddy" version 2>&1)" ;;
    apache) [[ -x "${install_dir}/bin/httpd" ]] || return 1; output="$("${install_dir}/bin/httpd" -v 2>&1)" ;;
    php) [[ -x "${install_dir}/bin/php" ]] || return 1; output="$("${install_dir}/bin/php" -v 2>&1)" ;;
    java) command -v java >/dev/null 2>&1 || return 1; output="$(java -version 2>&1)" ;;
    tomcat) [[ -x "${install_dir}/bin/version.sh" ]] || return 1; output="$("${install_dir}/bin/version.sh" 2>&1 | awk -F: '/Server number/{print $2; exit}')" ;;
    mysql|mariadb|percona) [[ -x "${install_dir}/bin/mysql" ]] || return 1; output="$("${install_dir}/bin/mysql" --version 2>&1)" ;;
    postgresql) [[ -x "${install_dir}/bin/psql" ]] || return 1; output="$("${install_dir}/bin/psql" --version 2>&1)" ;;
    mongodb) [[ -x "${install_dir}/bin/mongod" ]] || return 1; output="$("${install_dir}/bin/mongod" --version 2>&1)" ;;
    nodejs) [[ -x "${install_dir}/bin/node" ]] || return 1; output="$("${install_dir}/bin/node" --version 2>&1)" ;;
    pureftpd) [[ -x "${install_dir}/sbin/pure-ftpd" ]] || return 1; output="$("${install_dir}/sbin/pure-ftpd" --help 2>&1 | head -n 1)" ;;
    phpmyadmin) [[ -f "${install_dir}/README" ]] || return 1; output="$(awk '/Version/{print $2; exit}' "${install_dir}/README")" ;;
    memcached) [[ -x "${install_dir}/bin/memcached" ]] || return 1; output="$("${install_dir}/bin/memcached" -h 2>&1 | head -n 1)" ;;
    redis) [[ -x "${install_dir}/bin/redis-server" ]] || return 1; output="$("${install_dir}/bin/redis-server" --version 2>&1)" ;;
    *) return 1 ;;
  esac
  if [[ "${component_id}" =~ ^(mysql|mariadb|percona)$ ]]; then
    printf '%s\n' "${output}" | grep -Eo '(Distrib|Ver) [0-9]+(\.[0-9]+){1,3}([.-][0-9]+)?' |
      awk '{print $2}' | head -n 1
    return
  fi
  if [[ "${component_id}" == "caddy" ]]; then
    # Caddy's version output may include build metadata or other numeric
    # values. Only accept a semantic version so timestamps cannot pass as the
    # installed runtime version.
    printf '%s\n' "${output}" | grep -Eo 'v?[0-9]+\.[0-9]+\.[0-9]+([.-][0-9]+)?' |
      awk 'NR == 1 { sub(/^v/, ""); print }'
    return
  fi
  printf '%s\n' "${output}" | grep -Eo '[0-9]+(\.[0-9]+){0,3}([.-][0-9]+)?' | head -n 1
}
version_matches() {
  local actual
  actual="$(component_version 2>/dev/null || true)"
  if [[ "${component_id}" == "java" && "${software_version}" == "8" ]]; then
    [[ "${actual}" == 1.8* || "${actual}" == 8* ]]
    return
  fi
  [[ "${actual}" == "${software_version}"* ]]
}
service_active() {
  local unit
  [[ -z "${service_name}" ]] && return 0
  unit="$(resolve_service_unit active 2>/dev/null || true)"
  [[ -n "${unit}" ]] || unit="${service_name}.service"
  systemctl is-active --quiet "${unit}" || return 1
  if [[ "${component_id}" == "tomcat" ]]; then
    tomcat_ready
  fi
}
disable_service() {
  [[ -z "${service_name}" ]] && return 0
  [[ "${legacy_migrated_active:-false}" == "true" ||
    "${legacy_migrated_enabled:-false}" == "true" ]] && return 0
  stop_service
  systemctl disable "${service_name}.service" 2>/dev/null || true
}
verify_installed() {
  version_matches || return 1
  if [[ "${component_id}" == "caddy" ]]; then
    "${install_dir}/bin/caddy" validate --config "${install_dir}/conf/Caddyfile" \
      --adapter caddyfile >/dev/null 2>&1 || return 1
  fi
  [[ -z "${service_name}" ]] || service_unit_ready
}
caddy_verification_diagnostics() {
  [[ "${component_id}" == "caddy" ]] || return 0
  local actual unit load_state config_status
  actual="$(component_version 2>/dev/null || true)"
  unit="$(resolve_service_unit status 2>/dev/null || true)"
  load_state="$(systemctl_property_value "${unit:-oneinstack-caddy.service}" LoadState 2>/dev/null || true)"
  config_status=failed
  if [[ -x "${install_dir}/bin/caddy" && -f "${install_dir}/conf/Caddyfile" ]] &&
    "${install_dir}/bin/caddy" validate --config "${install_dir}/conf/Caddyfile" \
      --adapter caddyfile >/dev/null 2>&1; then
    config_status=passed
  fi
  printf 'Caddy verification diagnostics: expected_version=%s actual_version=%s binary=%s config=%s service_unit=%s load_state=%s\n' \
    "${software_version}" "${actual:-unavailable}" \
    "$([[ -x "${install_dir}/bin/caddy" ]] && printf present || printf missing)" \
    "${config_status}" "${unit:-unresolved}" "${load_state:-unknown}" >&2
}
verify_component() { verify_installed && service_active; }
snapshot_existing_component() {
  local migration_root="${state_dir}/migration"
  [[ -e "${install_dir}" ]] || return 0
  rm -rf -- "${migration_root}"
  install -d -m 0700 -- "${migration_root}"
  if [[ -n "${service_name}" ]]; then
    systemctl is-active --quiet "${service_name}.service" 2>/dev/null && : >"${migration_root}/was-active" || true
    systemctl is-enabled --quiet "${service_name}.service" 2>/dev/null && : >"${migration_root}/was-enabled" || true
    systemctl stop "${service_name}.service" 2>/dev/null || true
    [[ ! -f "/etc/systemd/system/${service_name}.service" ]] ||
      cp -a -- "/etc/systemd/system/${service_name}.service" "${migration_root}/service.unit"
  fi
  mv -- "${install_dir}" "${migration_root}/install"
  : >"${migration_root}/external-detected"
  emit_progress 20 migration.snapshot.created "${component_name} existing installation snapshot created"
}
restore_existing_component() {
  local migration_root="${state_dir}/migration"
  [[ -f "${migration_root}/external-detected" ]] || return 0
  stop_service
  rm -rf -- "${install_dir}"
  [[ ! -d "${migration_root}/install" ]] || mv -- "${migration_root}/install" "${install_dir}"
  if [[ -n "${service_name}" && -f "${migration_root}/service.unit" ]]; then
    cp -a -- "${migration_root}/service.unit" "/etc/systemd/system/${service_name}.service"
    systemctl daemon-reload
    [[ -f "${migration_root}/was-enabled" ]] && systemctl enable "${service_name}.service" 2>/dev/null || true
    [[ -f "${migration_root}/was-active" ]] && systemctl start "${service_name}.service" 2>/dev/null || true
  fi
  rm -rf -- "${migration_root}"
  rm -f -- "${state_dir}/installed.json"
  emit_progress 100 rollback.service.restored "${component_name} previous installation restored"
}
commit_existing_component() {
  local migration_root="${state_dir}/migration"
  [[ -f "${migration_root}/external-detected" ]] || return 0
  rm -rf -- "${migration_root}"
  emit_progress 95 migration.commit.completed "${component_name} previous installation replacement committed"
}
write_state() {
  if [[ "${component_id}" == "phpmyadmin" ]]; then
    phpmyadmin_write_state
    return 0
  fi
  local actual
  actual="$(component_version)"
  install -d -m 0750 -- "${state_dir}"
  printf '{"component":"%s","softwareVersion":"%s","runtimeVersion":"%s","upstreamCommit":"%s"}\n' \
    "${component_id}" "${software_version}" "${actual}" "${upstream_commit}" \
    >"${state_dir}/installed.json"
  chmod 0640 "${state_dir}/installed.json"
}
apache_target_process_pids() {
  local proc_dir pid actual expected
  expected="${install_dir}/bin/httpd"
  for proc_dir in /proc/[0-9]*/exe; do
    [[ -e "${proc_dir}" ]] || continue
    pid="${proc_dir#/proc/}"
    pid="${pid%/exe}"
    [[ "${pid}" =~ ^[0-9]+$ ]] || continue
    actual="$(readlink -f -- "${proc_dir}" 2>/dev/null || true)"
    [[ "${actual}" == "${expected}" || "${actual}" == "${expected} (deleted)" ]] || continue
    printf '%s\n' "${pid}"
  done
}
apache_stop_target_processes() {
  local attempt pid service_unit legacy_unit target_binary config_file
  local pids=""
  target_binary="${install_dir}/bin/httpd"
  config_file="${install_dir}/conf/httpd.conf"
  service_unit="$(resolve_service_unit stop 2>/dev/null || true)"
  [[ -z "${service_unit}" ]] || systemctl stop "${service_unit}" 2>/dev/null || true
  for legacy_unit in httpd.service apache2.service apache.service; do
    [[ "${legacy_unit}" == "${service_unit}" ]] && continue
    if legacy_service_matches_target "${legacy_unit}"; then
      systemctl stop "${legacy_unit}" 2>/dev/null || true
    fi
  done
  pids="$(apache_target_process_pids)"
  if [[ -n "${pids}" ]] && [[ -x "${target_binary}" ]]; then
    if [[ -f "${config_file}" ]]; then
      "${target_binary}" -k graceful-stop -f "${config_file}" >/dev/null 2>&1 || true
    else
      "${target_binary}" -k stop >/dev/null 2>&1 || true
    fi
  fi
  for attempt in {1..40}; do
    pids="$(apache_target_process_pids)"
    [[ -z "${pids}" ]] && break
    sleep 0.25
  done
  if [[ -n "${pids}" ]]; then
    for pid in ${pids}; do kill -TERM "${pid}" 2>/dev/null || true; done
    for attempt in {1..40}; do
      pids="$(apache_target_process_pids)"
      [[ -z "${pids}" ]] && break
      sleep 0.25
    done
  fi
  if [[ -n "${pids}" ]]; then
    for pid in ${pids}; do kill -KILL "${pid}" 2>/dev/null || true; done
    for attempt in {1..20}; do
      pids="$(apache_target_process_pids)"
      [[ -z "${pids}" ]] && break
      sleep 0.25
    done
  fi
  [[ -z "${pids}" ]] || die "${component_name} target processes did not stop; port cleanup was not completed."
  if [[ -n "${service_unit}" ]] && systemctl is-active --quiet "${service_unit}" 2>/dev/null; then
    die "${component_name} service ${service_unit} did not become inactive."
  fi
}
stop_service() {
  apache_stop_target_processes
}
disable_service() {
  [[ -z "${service_name}" ]] && return 0
  [[ "${legacy_migrated_active:-false}" == "true" ||
    "${legacy_migrated_enabled:-false}" == "true" ]] && return 0
  stop_service
  systemctl disable "${service_name}.service" 2>/dev/null || true
  local legacy_unit
	for legacy_unit in httpd.service apache2.service apache.service; do
		if legacy_service_matches_target "${legacy_unit}"; then
			systemctl disable "${legacy_unit}" 2>/dev/null || true
		fi
	done
}
apache_cancel_start() {
  systemctl stop --no-block "${apache_start_unit}.service" 2>/dev/null || true
  exit 130
}
apache_start_service() {
  local unit="$1" state result deadline pids
  [[ -n "${unit}" ]] || die "${component_name} service unit is missing."
  if service_unit_active "${unit}"; then
    return 0
  fi
  pids="$(apache_target_process_pids)"
  if [[ -n "${pids}" ]]; then
    apache_stop_target_processes
  fi
  apache_start_unit="${unit%.service}"
  trap apache_cancel_start TERM INT
  if ! systemctl start --no-block "${unit}"; then
    trap - TERM INT
    die "${unit} start job could not be queued."
  fi
  deadline=$((SECONDS + 180))
  while (( SECONDS < deadline )); do
    state="$(systemctl is-active "${unit}" 2>/dev/null || true)"
    case "${state}" in
      active)
        trap - TERM INT
        return 0
        ;;
      failed)
        result="$(systemctl_property_value "${unit}" Result 2>/dev/null || true)"
        trap - TERM INT
        die "${unit} failed to start${result:+ (${result})}."
        ;;
    esac
    sleep 1
  done
  systemctl stop --no-block "${unit}" 2>/dev/null || true
  trap - TERM INT
  die "${unit} start timed out after 180 seconds."
}
remove_managed_apache_init_scripts() {
  local init_script
  for init_script in /etc/init.d/httpd /etc/init.d/apache2 /etc/init.d/apache; do
    [[ -f "${init_script}" ]] || continue
    grep -Fq -- "${install_dir}" "${init_script}" || continue
    rm -f -- "${init_script}"
  done
}

# Apache-specific implementation.  The historical development adapter above
# is intentionally left in place for published package compatibility, but all
# Apache actions below use these focused helpers so an Apache task cannot run
# another component's installer or silently change Web Server ownership.
package_version="1.0.35"
software_version="${SOFTWARE_VERSION:-}"
apache_port="${PORT:-${APACHE_PORT:-80}}"
php_fpm_socket="${PHP_FPM_SOCKET:-/dev/shm/php-cgi.sock}"
install_dir="${INSTALL_DIR:-/usr/local/apache}"
web_root="${WEB_ROOT:-/data/wwwroot}"
log_dir="${LOG_DIR:-/data/wwwlogs}"
web_vhost_root="${WEB_VHOST_ROOT:-/usr/local/one/vhost}"
run_user="${RUN_USER:-www}"
run_group="${RUN_GROUP:-www}"
install_mode="${ONEINSTACK_INSTALL_MODE:-center}"
offline_package_path="${ONEINSTACK_OFFLINE_PACKAGE_PATH:-}"
uninstall_data_policy="${UNINSTALL_DATA_POLICY:-preserve}"
uninstall_confirm_data_deletion="${UNINSTALL_CONFIRM_DATA_DELETION:-false}"
state_root="${ONEINSTACK_COMPONENT_STATE:-/var/lib/oneinstack/components}"
state_dir="${state_root}/apache"
install_parameters_file="${state_dir}/install-parameters"
rollback_dir="${state_dir}/rollback"
managed_path_acl_file="${state_dir}/managed-path-acl"
transaction_path_acl_file="${rollback_dir}/path-acl-added"
config_backup_root="${state_dir}/config-backups"
unit_file="/etc/systemd/system/oneinstack-httpd.service"
config_file="${install_dir}/conf/httpd.conf"
managed_config_dir="${install_dir}/conf/oneinstack"
managed_config_file="${managed_config_dir}/oneinstack.conf"
legacy_service="httpd.service"
source_archive="httpd-2.4.71.tar.gz"
source_url="https://downloads.apache.org/httpd/httpd-2.4.71.tar.gz"
source_sha256="6b0433674ded858d2ac01e95345935ce127d5d287471762f0a7f10f4969cbfe8"
apr_archive="apr-1.7.6.tar.gz"
apr_url="https://archive.apache.org/dist/apr/apr-1.7.6.tar.gz"
apr_sha256="6a10e7f7430510600af25fabf466e1df61aaae910bf1dc5d10c44a4433ccc81d"
apr_util_archive="apr-util-1.6.6.tar.gz"
apr_util_url="https://downloads.apache.org/apr/apr-util-1.6.6.tar.gz"
apr_util_sha256="acd5f38440eda830e40c4fe35c2a6b8119493cfdba9c9d73d985c317beb4e4f8"
nghttp2_archive="nghttp2-1.68.1.tar.gz"
nghttp2_url="https://github.com/nghttp2/nghttp2/releases/download/v1.68.1/nghttp2-1.68.1.tar.gz"
nghttp2_sha256="ceb434c1f9dfe2a9d305b6b797786fb9227484dfa88508d14ca1c50263db55d3"
host_architecture=""
os_id=""
os_version=""
os_major=""
os_family=""
package_manager=""
work_dir=""

apache_json_escape() {
  local value="$1"
  value="${value//\\/\\\\}"
  value="${value//\"/\\\"}"
  value="${value//$'\n'/ }"
  printf '%s' "${value}"
}

apache_legacy_unit_path() {
  local unit="${1:-${legacy_service}}" fragment
  fragment="$(systemctl_property_value "${unit}" FragmentPath 2>/dev/null || true)"
  [[ -n "${fragment}" && -f "${fragment}" ]] || return 1
  case "${fragment}" in
    /etc/systemd/system/httpd.service|/lib/systemd/system/httpd.service|/usr/lib/systemd/system/httpd.service|\
    /etc/systemd/system/apache2.service|/lib/systemd/system/apache2.service|/usr/lib/systemd/system/apache2.service|\
    /etc/systemd/system/apache.service|/lib/systemd/system/apache.service|/usr/lib/systemd/system/apache.service)
      printf '%s\n' "${fragment}" ;;
    *) return 1 ;;
  esac
}

apache_legacy_unit_is_unowned() {
  local path="$1"
  if command -v dpkg-query >/dev/null 2>&1; then
    ! dpkg-query -S "${path}" >/dev/null 2>&1
  elif command -v rpm >/dev/null 2>&1; then
    ! rpm -qf "${path}" >/dev/null 2>&1
  else
    return 1
  fi
}

apache_legacy_service_loaded() {
  local unit="${1:-${legacy_service}}" load_state
  load_state="$(systemctl_property_value "${unit}" LoadState 2>/dev/null || true)"
  [[ -n "${load_state}" && "${load_state}" != not-found ]]
}

apache_legacy_service_points_target() {
  local unit="${1:-${legacy_service}}" exec_start unit_path
  [[ "${unit}" == httpd.service || "${unit}" == apache2.service || "${unit}" == apache.service ]] || return 1
  exec_start="$(systemctl_property_value "${unit}" ExecStart 2>/dev/null || true)"
  [[ "${exec_start}" == *"${install_dir}/bin/apachectl"* ||
    "${exec_start}" == *"${install_dir}/bin/httpd"* ]] || return 1
  unit_path="$(apache_legacy_unit_path "${unit}" 2>/dev/null || true)"
  [[ -n "${unit_path}" ]] || return 1
}

apache_legacy_service_matches_target() {
  local unit="${1:-${legacy_service}}" unit_path
  apache_legacy_service_loaded "${unit}" || return 1
  apache_legacy_service_points_target "${unit}" || return 1
  unit_path="$(apache_legacy_unit_path "${unit}" 2>/dev/null || true)"
  [[ -n "${unit_path}" ]] || return 1
  apache_legacy_unit_is_unowned "${unit_path}"
}

apache_legacy_target_process_pid() {
  local pid="${1:-}" actual
  [[ "${pid}" =~ ^[0-9]+$ && -e "/proc/${pid}/exe" ]] || return 1
  actual="$(readlink -f -- "/proc/${pid}/exe" 2>/dev/null || true)"
  [[ "${actual}" == "${install_dir}/bin/httpd" ||
    "${actual}" == "${install_dir}/bin/httpd (deleted)" ]]
}

apache_legacy_target_process_detected() {
  local pid
  while IFS= read -r pid; do
    [[ -n "${pid}" ]] || continue
    apache_legacy_target_process_pid "${pid}" && return 0
  done < <(apache_target_process_pids)
  return 1
}

# The historical helper only matched a direct httpd ExecStart.  Keep service
# actions safe for old OneinStack Apache units that start through apachectl.
legacy_service_matches_target() {
  [[ "${component_id}" == apache ]] || return 1
  apache_legacy_service_matches_target "${1:-${legacy_service}}"
}

apache_legacy_installation_detected() {
  [[ "${component_id}" == apache ]] || return 1
  if apache_legacy_service_loaded "${legacy_service}"; then
    apache_legacy_service_points_target "${legacy_service}" || return 1
    local unit_path
    unit_path="$(apache_legacy_unit_path "${legacy_service}" 2>/dev/null || true)"
    [[ -n "${unit_path}" ]] || return 1
    apache_legacy_unit_is_unowned "${unit_path}"
    return
  fi
  apache_legacy_target_process_detected
}

apache_validate_identifier() {
  [[ "$1" =~ ^[a-z_][a-z0-9_-]{0,30}$ ]] || die "Invalid account identifier: $1"
}

apache_validate_path() {
  local value="$1" label="$2"
  [[ "${value}" == /* && "$(realpath -m -- "${value}")" == "${value}" ]] ||
    die "${label} must be a normalized absolute path."
  [[ "${value}" != *[[:space:]\"\'\;\|\&\$\`]* ]] ||
    die "${label} contains unsupported characters."
  [[ "${value}" != *\** && "${value}" != *\?* && "${value}" != *\[* && "${value}" != *\]* ]] ||
    die "${label} contains unsupported glob characters."
  case "${value}" in
    /|/usr|/usr/local|/etc|/var|/data|/home|/root)
      die "${label} is too broad: ${value}" ;;
  esac
}

apache_normalize_web_root() {
  local value="${1%/}"
  if [[ "${value}" =~ ^/data/wwwroot(/default)+$ ]]; then
    printf '/data/wwwroot'
  else
    printf '%s' "${value}"
  fi
}

apache_validate_web_root() {
  local value="$1"
  apache_validate_path "${value}" WEB_ROOT
  case "${value}" in
    /data/wwwroot) ;;
    *) die "WEB_ROOT must be /data/wwwroot for Panel and phpMyAdmin compatibility." ;;
  esac
}

apache_validate_log_dir() {
  local value="$1"
  apache_validate_path "${value}" LOG_DIR
}

apache_load_install_parameters() {
  [[ -r "${install_parameters_file}" ]] || return 0
  local requested_port="${apache_port}" requested_socket="${php_fpm_socket}"
  local requested_web_root="${web_root}" requested_log_dir="${log_dir}"
  local requested_vhost_root="${web_vhost_root}" key value
  while IFS='=' read -r key value; do
    case "${key}" in
      PORT) apache_port="${value}" ;;
      PHP_FPM_SOCKET) php_fpm_socket="${value}" ;;
      WEB_ROOT) web_root="${value}" ;;
      LOG_DIR) log_dir="${value}" ;;
      WEB_VHOST_ROOT) web_vhost_root="${value}" ;;
      RUN_USER) run_user="${value}" ;;
      RUN_GROUP) run_group="${value}" ;;
    esac
  done <"${install_parameters_file}"
  [[ "${ONEINSTACK_PARAMETER_PORT_EXPLICIT:-false}" == true ]] && apache_port="${requested_port}"
  [[ "${ONEINSTACK_PARAMETER_PHP_FPM_SOCKET_EXPLICIT:-false}" == true ]] && php_fpm_socket="${requested_socket}"
  [[ "${ONEINSTACK_PARAMETER_WEB_ROOT_EXPLICIT:-false}" == true ]] && web_root="${requested_web_root}"
  [[ "${ONEINSTACK_PARAMETER_LOG_DIR_EXPLICIT:-false}" == true ]] && log_dir="${requested_log_dir}"
  [[ "${ONEINSTACK_PARAMETER_WEB_VHOST_ROOT_EXPLICIT:-false}" == true ]] && web_vhost_root="${requested_vhost_root}"
  return 0
}

apache_detect_host() {
  [[ -r /etc/os-release ]] || die "/etc/os-release is unavailable."
  source /etc/os-release
  os_id="${ID:-}"
  os_version="${VERSION_ID:-}"
  os_major="${os_version%%.*}"
  case "${os_id}" in
    ubuntu) [[ "${os_version}" == 22.04 || "${os_version}" == 24.04 || "${os_version}" == 26.04 ]] || die "Unsupported Ubuntu release: ${os_version}"; os_family=debian ;;
    debian) [[ "${os_major}" == 11 || "${os_major}" == 12 || "${os_major}" == 13 ]] || die "Unsupported Debian release: ${os_version}"; os_version="${os_major}"; os_family=debian ;;
    rhel|rocky|almalinux|ol) [[ "${os_major}" == 8 || "${os_major}" == 9 || "${os_major}" == 10 ]] || die "Unsupported RHEL-family release: ${os_id} ${os_version}"; os_version="${os_major}"; os_family=rhel ;;
    centos) [[ "${os_major}" == 7 || "${os_major}" == 8 || "${os_major}" == 9 || "${os_major}" == 10 ]] || die "Unsupported CentOS release: ${os_version}"; os_version="${os_major}"; os_family=rhel ;;
    fedora) os_family=rhel ;;
    amzn) [[ "${os_major}" == 2023 ]] || die "Unsupported Amazon Linux release: ${os_version}"; os_family=rhel ;;
    sles) [[ "${os_major}" == 15 || "${os_major}" == 16 ]] || die "Unsupported SLES release: ${os_version}"; os_version="${os_major}"; os_family=suse ;;
    opensuse-leap|opensuse-tumbleweed|opensuse) os_family=suse ;;
    *) die "Unsupported Linux distribution: ${os_id:-unknown} ${os_version:-unknown}" ;;
  esac
  case "$(uname -m)" in
    x86_64) host_architecture=amd64 ;;
    aarch64|arm64) host_architecture=arm64 ;;
    *) die "Only amd64 and arm64 are supported by this package." ;;
  esac
  case "${os_id}:${os_version}:${host_architecture}" in
    ubuntu:22.04:amd64|ubuntu:24.04:amd64|ubuntu:26.04:amd64|debian:12:amd64|rocky:9:amd64|centos:7:amd64|ubuntu:24.04:arm64) ;;
    *) die "UNSUPPORTED_PLATFORM: Apache 2.4.71 has no qualified source lifecycle and offline dependency set for ${os_id} ${os_version} ${host_architecture}; select a Center-published verified combination." ;;
  esac
  case "${os_family}" in
    debian) package_manager=apt ;;
    rhel) if [[ "${os_id}" == centos && "${os_major}" == 7 ]] || ! command -v dnf >/dev/null 2>&1; then package_manager=yum; else package_manager=dnf; fi ;;
    suse) package_manager=zypper ;;
  esac
}

apache_bundle_file() {
  printf '%s/artifacts/%s/%s\n' "${offline_package_path}" "${host_architecture}" "$1"
}

apache_verify_bundle_file() {
  local file="$1" relative expected
  [[ "${file}" == "${offline_package_path}"/* && -f "${file}" ]] || return 1
  relative="${file#"${offline_package_path}/"}"
  expected="$(awk -v path="${relative}" '$2 == path {print $1; exit}' "${offline_package_path}/files.sha256" 2>/dev/null || true)"
  [[ "${expected}" =~ ^[a-fA-F0-9]{64}$ ]] || return 1
  printf '%s  %s\n' "${expected}" "${file}" | sha256sum --check --status
}

apache_dependency_repository_id() {
  [[ "${package_manager}" == dnf ]] || return 0
  case "${os_id}:${os_major}" in
    rocky:9|rocky:10|almalinux:9|almalinux:10|ol:9|ol:10|centos:9|centos:10)
      printf '%s\n' crb ;;
    rocky:8|almalinux:8|ol:8|centos:8)
      printf '%s\n' powertools ;;
  esac
}

apache_dependency_repository_available() {
  local repository_id="$1"
  [[ -n "${repository_id}" ]] || return 0
  "${package_manager}" repolist all 2>/dev/null |
    awk -v repository_id="${repository_id}" '$1 == repository_id {found = 1} END {exit !found}'
}

apache_dependency_repository_error() {
  local repository_id="$1" distribution="${os_id} ${os_major}"
  case "${os_id}" in
    rocky) distribution="Rocky Linux ${os_major}" ;;
    almalinux) distribution="AlmaLinux ${os_major}" ;;
    ol) distribution="Oracle Linux ${os_major}" ;;
    centos) distribution="CentOS ${os_major}" ;;
  esac
  die "APACHE_DEPENDENCY_REPOSITORY_UNAVAILABLE: ${distribution} requires libnghttp2-devel from the ${repository_id} repository. Enable the ${repository_id} repository and refresh DNF metadata before retrying."
}

apache_check_dependency_repository() {
  [[ "${install_mode}" == offline || "${package_manager}" != dnf ]] && return 0
  rpm -q libnghttp2-devel >/dev/null 2>&1 && return 0
  local repository_id
  repository_id="$(apache_dependency_repository_id || true)"
  [[ -z "${repository_id}" ]] && return 0
  apache_dependency_repository_available "${repository_id}" ||
    apache_dependency_repository_error "${repository_id}"
}

apache_offline_rpm_package_present() {
  local package_dir="$1" package_name="$2" package_file
  if command -v rpm >/dev/null 2>&1; then
    while IFS= read -r -d '' package_file; do
      if rpm -qp --qf '%{NAME}\n' "${package_file}" 2>/dev/null | grep -Fxq "${package_name}"; then
        return 0
      fi
    done < <(find "${package_dir}" -maxdepth 1 -type f -name '*.rpm' -print0 2>/dev/null)
  else
    find "${package_dir}" -maxdepth 1 -type f -name "${package_name}-*.rpm" -print -quit 2>/dev/null | grep -q .
  fi
  return 1
}

apache_validate_offline_bundle() {
  local package_dir="${offline_package_path}/packages/${os_id}/${os_version}/${host_architecture}"
  [[ -d "${offline_package_path}" ]] || die "Offline Apache Bundle is unavailable."
  [[ -f "${offline_package_path}/manifest.yaml" ]] || die "Offline Apache Bundle manifest is missing."
  [[ -f "${offline_package_path}/files.sha256" ]] || die "Offline Apache Bundle checksum file is missing."
  [[ -f "${offline_package_path}/bundle-info" ]] || die "Offline Apache Bundle metadata is missing."
  grep -Fxq 'component=apache' "${offline_package_path}/bundle-info" || die "Offline Apache Bundle component metadata is invalid."
  grep -Fxq "packageVersion=${package_version}" "${offline_package_path}/bundle-info" || die "Offline Apache Bundle package version metadata does not match ${package_version}."
  grep -Fxq 'softwareVersion=2.4.71' "${offline_package_path}/bundle-info" || die "Offline Apache Bundle software version metadata does not match 2.4.71."
  grep -Fxq "osId=${os_id}" "${offline_package_path}/bundle-info" || die "Offline Apache Bundle distribution metadata does not match ${os_id}."
  grep -Fxq "osVersion=${os_version}" "${offline_package_path}/bundle-info" || die "Offline Apache Bundle release metadata does not match ${os_version}."
  grep -Fxq "architecture=${host_architecture}" "${offline_package_path}/bundle-info" || die "Offline Apache Bundle architecture metadata does not match ${host_architecture}."
  grep -Eq '^[[:space:]]+id:[[:space:]]+apache[[:space:]]*$' "${offline_package_path}/manifest.yaml" || die "Offline Bundle component is not Apache."
  awk -v version="${package_version}" '$1 == "version:" && $2 == version {found = 1} END {exit !found}' "${offline_package_path}/manifest.yaml" || die "Offline Apache Bundle package version does not match ${package_version}."
  grep -Eq '^[[:space:]]+-[[:space:]]+2\.4\.71[[:space:]]*$' "${offline_package_path}/manifest.yaml" || die "Offline Apache Bundle software version does not match 2.4.71."
  [[ -d "${package_dir}" ]] || die "Offline Apache dependencies are missing for ${os_id} ${os_version} ${host_architecture}."
  local artifact
  for artifact in "${source_archive}" "${apr_archive}" "${apr_util_archive}" "${nghttp2_archive}"; do
    artifact="$(apache_bundle_file "${artifact}")"
    [[ -f "${artifact}" ]] || die "Offline Apache source artifact is missing: ${artifact##*/}"
    apache_verify_bundle_file "${artifact}" || die "Offline Apache Bundle checksum mismatch: ${artifact##*/}"
  done
  (cd "${offline_package_path}" && sha256sum -c files.sha256 --status) || die "Offline Apache Bundle checksum verification failed."
  local package_count
  package_count="$(find "${package_dir}" -maxdepth 1 -type f \( -name '*.deb' -o -name '*.rpm' \) -print -quit 2>/dev/null || true)"
  [[ -n "${package_count}" ]] || die "Offline Apache dependency packages are missing."
  case "${package_manager}" in
    apt)
      find "${package_dir}" -maxdepth 1 -type f -name 'acl_*.deb' -print -quit 2>/dev/null | grep -q . ||
        die "APACHE_DEPENDENCY_PACKAGE_MISSING: Offline Apache Bundle must include the acl DEB."
      ;;
    dnf|yum|zypper)
      apache_offline_rpm_package_present "${package_dir}" libnghttp2-devel ||
        die "APACHE_DEPENDENCY_PACKAGE_MISSING: Offline Apache Bundle for ${os_id} ${os_version} must include the libnghttp2-devel RPM."
      apache_offline_rpm_package_present "${package_dir}" acl ||
        die "APACHE_DEPENDENCY_PACKAGE_MISSING: Offline Apache Bundle must include the acl RPM."
      ;;
  esac
}

apache_validate_inputs() {
  apache_load_install_parameters
  [[ "${software_version}" == 2.4.71 ]] || die "Unsupported Apache version: ${software_version}; select a Center-published exact release."
  [[ "${apache_port}" =~ ^[0-9]+$ && "${apache_port}" -ge 1 && "${apache_port}" -le 65535 ]] || die "port must be a valid TCP port."
  [[ "${install_dir}" == /usr/local/apache ]] || die "INSTALL_DIR is fixed at /usr/local/apache for Apache Web Server compatibility."
  apache_validate_path "${install_dir}" INSTALL_DIR
  apache_validate_path "${php_fpm_socket}" PHP_FPM_SOCKET
  apache_validate_web_root "${web_root}"
  apache_validate_log_dir "${log_dir}"
  [[ "${web_vhost_root}" == /usr/local/one/vhost ]] ||
    die "WEB_VHOST_ROOT is fixed at /usr/local/one/vhost for Panel website compatibility."
  apache_validate_path "${web_vhost_root}" WEB_VHOST_ROOT
  apache_validate_identifier "${run_user}"
  apache_validate_identifier "${run_group}"
  apache_validate_path "${state_root}" ONEINSTACK_COMPONENT_STATE
  [[ "${install_mode}" == center || "${install_mode}" == offline ]] || die "ONEINSTACK_INSTALL_MODE must be center or offline."
  if [[ "${install_mode}" == offline ]]; then
    [[ -n "${offline_package_path}" && "${offline_package_path}" == /* && "$(realpath -m -- "${offline_package_path}")" == "${offline_package_path}" ]] || die "Offline installation requires a normalized absolute Bundle path."
    apache_detect_host
    apache_validate_offline_bundle
  elif [[ -n "${offline_package_path}" ]]; then
    die "ONEINSTACK_OFFLINE_PACKAGE_PATH cannot be used in Center mode."
  fi
  [[ "${uninstall_data_policy}" == preserve || "${uninstall_data_policy}" == delete ]] || die "UNINSTALL_DATA_POLICY must be preserve or delete."
  [[ "${uninstall_confirm_data_deletion}" == true || "${uninstall_confirm_data_deletion}" == false ]] || die "UNINSTALL_CONFIRM_DATA_DELETION must be true or false."
}

apache_require_owned_installation() {
  [[ -f "${state_dir}/installed.json" ]] ||
    die "APACHE_EXTERNAL_OWNERSHIP: OneinStack Apache ownership state is missing."
  grep -Eq '"component"[[:space:]]*:[[:space:]]*"apache"' "${state_dir}/installed.json" ||
    die "APACHE_EXTERNAL_OWNERSHIP: Apache state is not owned by the Apache component."
  if [[ -f "${unit_file}" ]] && ! grep -Fq -- "ExecStart=${install_dir}/bin/httpd -DFOREGROUND -f ${config_file}" "${unit_file}"; then
    die "APACHE_EXTERNAL_OWNERSHIP: ${unit_file} is not the OneinStack Apache service."
  fi
}

apache_check_web_server_conflicts() {
  local unit path process_line process_pid process_details package_name load_state legacy_migration_allowed=false
  local -a units=(oneinstack-nginx.service nginx.service oneinstack-openresty.service openresty.service oneinstack-tengine.service tengine.service oneinstack-caddy.service caddy.service httpd.service apache2.service apache.service)
  apache_legacy_installation_detected && legacy_migration_allowed=true || true
  for unit in "${units[@]}"; do
    [[ "${unit}" == "${service_name}.service" ]] && continue
    load_state="$(systemctl_property_value "${unit}" LoadState 2>/dev/null || true)"
    if [[ -n "${load_state}" && "${load_state}" != not-found ]]; then
      if [[ "${unit}" == "${legacy_service}" ]] && apache_legacy_installation_detected; then
        emit_progress 8 migration.legacy.detected "Detected a legacy OneinStack Apache installation; it will be migrated during install"
        continue
      fi
      die "WEB_SERVER_CONFLICT: ${unit} is installed; Web Server components are mutually exclusive."
    fi
  done
  while IFS= read -r process_line; do
    process_pid="${process_line%% *}"
    process_details="${process_line#* }"
    if apache_legacy_target_process_pid "${process_pid}"; then
      continue
    fi
    die "WEB_SERVER_CONFLICT: an external Web Server process is present: ${process_details}"
  done < <(ps -eo pid=,stat=,comm=,args= 2>/dev/null |
    awk '$2 !~ /^Z/ && ($3 == "nginx" || $3 == "openresty" || $3 == "tengine" || $3 == "caddy" || $3 == "httpd" || $3 == "apache2") {
      pid = $1
      $1 = ""
      $2 = ""
      sub(/^[[:space:]]+/, "")
      print pid " " $0
    }' || true)
  if command -v dpkg-query >/dev/null 2>&1; then
    for package_name in nginx nginx-core openresty tengine caddy apache2 apache2-bin; do
      if dpkg-query -W -f='${Status}' "${package_name}" 2>/dev/null | grep -q 'install ok installed'; then
        die "WEB_SERVER_CONFLICT: system package ${package_name} is installed; Web Server components are mutually exclusive."
      fi
    done
  elif command -v rpm >/dev/null 2>&1; then
    for package_name in nginx openresty tengine caddy httpd apache2; do
      if rpm -q "${package_name}" >/dev/null 2>&1; then
        die "WEB_SERVER_CONFLICT: system package ${package_name} is installed; Web Server components are mutually exclusive."
      fi
    done
  else
    die "WEB_SERVER_OWNERSHIP_UNKNOWN: neither dpkg-query nor rpm is available."
  fi
  for path in /etc/nginx/nginx.conf /etc/openresty/nginx.conf /etc/httpd/conf/httpd.conf /etc/apache2/apache2.conf /etc/caddy/Caddyfile; do
    [[ -f "${path}" ]] || continue
    die "WEB_SERVER_CONFLICT: external Web Server configuration exists at ${path}."
  done
  if command -v ss >/dev/null 2>&1 &&
    [[ "${APACHE_ALLOW_OWN_PORT:-false}" != true && "${legacy_migration_allowed}" != true ]]; then
    [[ -z "$(ss -H -ltn "sport = :${apache_port}" 2>/dev/null)" ]] || die "PORT_IN_USE: TCP port ${apache_port} is already occupied."
  fi
  local component
  for component in nginx openresty tengine caddy; do
    [[ ! -f "${state_root}/${component}/installed.json" ]] || die "WEB_SERVER_CONFLICT: managed ${component} installation state exists."
  done
}

apache_ensure_account() {
  getent group "${run_group}" >/dev/null 2>&1 || groupadd --system "${run_group}"
  id "${run_user}" >/dev/null 2>&1 || useradd --system --gid "${run_group}" --home-dir /nonexistent --shell /usr/sbin/nologin "${run_user}"
}

apache_prepare_runtime_directory() {
  local path="$1" mode="$2" owner="$3" current
  local -a missing=()
  if [[ -e "${path}" ]]; then
    [[ -d "${path}" && ! -L "${path}" ]] || die "APACHE_PATH_UNSAFE: ${path} is not a real directory."
    return 0
  fi
  [[ -f "${rollback_dir}/started" ]] || die "APACHE_PATH_OWNERSHIP_UNCERTAIN: ${path} cannot be created outside an installation transaction."
  current="${path}"
  while [[ ! -e "${current}" ]]; do
    missing+=("${current}")
    current="$(dirname -- "${current}")"
  done
  [[ -d "${current}" && ! -L "${current}" ]] || die "APACHE_PATH_UNSAFE: ${current} is not a real directory."
  local index
  for ((index=${#missing[@]}; index > 0; index--)); do
    current="${missing[index - 1]}"
    if [[ "${current}" == "${path}" ]]; then
      install -d -m "${mode}" -- "${current}"
      if [[ -n "${owner}" ]]; then chown "${owner}" -- "${current}"; fi
    else
      install -d -m 0755 -- "${current}"
    fi
    printf '%s\n' "${current}" >>"${rollback_dir}/created-directories"
  done
}

apache_parent_chain() {
  local path="$1" current="${path%/}"
  while [[ "${current}" != / ]]; do
    printf '%s\n' "${current}"
    current="$(dirname -- "${current}")"
  done
}

apache_check_runtime_parent_chain() {
  local path="$1" check_mode="${2:-required}" current acl entry mask
  while IFS= read -r current; do
    [[ -e "${current}" ]] || continue
    [[ -d "${current}" && ! -L "${current}" ]] ||
      die "APACHE_PATH_UNSAFE: ${current} is not a real directory."
    if id "${run_user}" >/dev/null 2>&1 && runtime_access_as "${run_user}" -x "${current}"; then
      continue
    fi
    if [[ "${check_mode}" == pre_dependencies ]] &&
      { ! command -v getfacl >/dev/null 2>&1 || ! command -v setfacl >/dev/null 2>&1; }; then
      continue
    fi
    require_command getfacl
    require_command setfacl
    acl="$(getfacl -cp -- "${current}")" || die "APACHE_PATH_ACL_UNAVAILABLE: cannot inspect ${current}."
    entry="$(awk -F: -v user="${run_user}" '$1 == "user" && $2 == user {print $3; exit}' <<<"${acl}")"
    [[ -z "${entry}" || "${entry}" == *x* ]] ||
      die "APACHE_PATH_ACL_CONFLICT: existing ${run_user} ACL on ${current} denies traversal."
    mask="$(awk -F: '$1 == "mask" && $2 == "" {print $3; exit}' <<<"${acl}")"
    [[ -z "${mask}" || "${mask}" == *x* ]] ||
      die "APACHE_PATH_ACL_CONFLICT: ACL mask on ${current} denies traversal."
  done < <(apache_parent_chain "${path}" | tac)
}

apache_check_runtime_paths() {
  local check_mode="${1:-required}"
  if [[ "${check_mode}" == pre_dependencies ]] &&
    { ! command -v getfacl >/dev/null 2>&1 || ! command -v setfacl >/dev/null 2>&1; }; then
    emit_progress 8 acl_validation_deferred "ACL validation will run after installing the declared dependencies."
  fi
  apache_check_runtime_parent_chain "${web_root}/default" "${check_mode}"
  apache_check_runtime_parent_chain "${log_dir}" "${check_mode}"
  apache_check_runtime_parent_chain "${web_vhost_root}/apache" "${check_mode}"
}

apache_grant_runtime_traversal() {
  local path="$1" current acl entry mask record
  while IFS= read -r current; do
    [[ -d "${current}" && ! -L "${current}" ]] || die "APACHE_PATH_UNSAFE: ${current} is not a real directory."
    if runtime_access_as "${run_user}" -x "${current}"; then continue; fi
    [[ -f "${rollback_dir}/started" ]] || die "APACHE_PATH_ACL_CONFLICT: ${current} needs a managed installation transaction."
    acl="$(getfacl -cp -- "${current}")" || die "APACHE_PATH_ACL_UNAVAILABLE: cannot inspect ${current}."
    entry="$(awk -F: -v user="${run_user}" '$1 == "user" && $2 == user {print $3; exit}' <<<"${acl}")"
    [[ -z "${entry}" ]] || die "APACHE_PATH_ACL_CONFLICT: preserving existing ${run_user} ACL on ${current}."
    mask="$(awk -F: '$1 == "mask" && $2 == "" {print $3; exit}' <<<"${acl}")"
    [[ -z "${mask}" || "${mask}" == *x* ]] || die "APACHE_PATH_ACL_CONFLICT: preserving ACL mask on ${current}."
    record="${run_user}"$'\t'"${current}"$'\t--x'
    printf '%s\n' "${record}" >>"${transaction_path_acl_file}"
    chmod 0600 "${transaction_path_acl_file}"
    if [[ -n "${mask}" ]]; then
      setfacl --no-mask -m "u:${run_user}:--x" -- "${current}"
    else
      setfacl -m "u:${run_user}:--x" -- "${current}"
    fi
    printf '%s\n' "${record}" >>"${managed_path_acl_file}"
    chmod 0600 "${managed_path_acl_file}"
    runtime_access_as "${run_user}" -x "${current}" || die "APACHE_PATH_PERMISSION_DENIED: ${run_user} cannot traverse ${current}."
  done < <(apache_parent_chain "${path}" | tac)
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
remove_managed_path_acl_entries() {
  local records_file="$1" acl_user acl_path expected_permissions current_permissions prior_acl applied_acl_hash current_acl_hash acl_backup
  [[ -f "${records_file}" ]] || return 0
  if ! command -v getfacl >/dev/null 2>&1 || ! command -v setfacl >/dev/null 2>&1; then
    printf 'WARNING: managed Apache path ACL could not be restored because ACL utilities are unavailable.\n' >&2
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
          acl_backup="$(mktemp "${state_dir}/.apache-acl-restore.XXXXXX")" || continue
          if printf '%s' "${prior_acl}" | base64 -d >"${acl_backup}" &&
            setfacl --set-file="${acl_backup}" -- "${acl_path}"; then
            rm -f -- "${acl_backup}"
            continue
          fi
          rm -f -- "${acl_backup}"
          printf 'WARNING: managed Apache path ACL could not be restored for %s.\n' "${acl_path}" >&2
        else
          setfacl --no-mask -x "u:${acl_user}" -- "${acl_path}" ||
            printf 'WARNING: managed Apache ACL entry could not be removed for %s.\n' "${acl_path}" >&2
        fi
      else
        setfacl --no-mask -x "u:${acl_user}" -- "${acl_path}" ||
          printf 'WARNING: managed Apache path ACL could not be restored for %s.\n' "${acl_path}" >&2
      fi
    elif [[ -n "${current_permissions}" ]]; then
      printf 'WARNING: managed Apache path ACL for %s was changed externally and was preserved.\n' "${acl_path}" >&2
    fi
  done <"${records_file}"
}
apache_restore_transaction_acl() {
  [[ -f "${transaction_path_acl_file}" ]] || return 0
  remove_managed_path_acl_entries "${transaction_path_acl_file}"
  if [[ -f "${managed_path_acl_file}" ]]; then
    local temporary
    temporary="$(mktemp "${state_dir}/.managed-path-acl.XXXXXX")"
    grep -Fvx -f "${transaction_path_acl_file}" "${managed_path_acl_file}" >"${temporary}" || true
    mv -f -- "${temporary}" "${managed_path_acl_file}"
  fi
}

apache_remove_managed_acl() {
  remove_managed_path_acl_entries "${managed_path_acl_file}"
  rm -f -- "${managed_path_acl_file}"
}

apache_restore_created_paths() {
  local path target
  if [[ -f "${rollback_dir}/created-phpmyadmin-links" ]]; then
    while IFS=$'\t' read -r path target; do
      [[ -L "${path}" && "$(readlink -- "${path}")" == "${target}" ]] || continue
      rm -f -- "${path}"
    done <"${rollback_dir}/created-phpmyadmin-links"
  fi
  if [[ -f "${rollback_dir}/created-index.sha256" ]] &&
    sha256sum --check --status "${rollback_dir}/created-index.sha256"; then
    rm -f -- "${web_root}/default/index.html"
  fi
  [[ -f "${rollback_dir}/created-directories" ]] || return 0
  while IFS= read -r path; do
    [[ -d "${path}" && ! -L "${path}" ]] || continue
    rmdir -- "${path}" 2>/dev/null || true
  done < <(tac "${rollback_dir}/created-directories")
}

apache_snapshot_configuration() {
  local staging
  if [[ -e "${rollback_dir}" || -L "${rollback_dir}" ]]; then
    [[ -d "${rollback_dir}" && ! -L "${rollback_dir}" &&
      -z "$(find "${rollback_dir}" -mindepth 1 -print -quit 2>/dev/null)" ]] ||
      die "APACHE_MIGRATION_PENDING: an Apache rollback snapshot already exists."
  fi
  [[ -d "${install_dir}" && ! -L "${install_dir}" &&
    -f "${config_file}" && ! -L "${config_file}" &&
    -f "${managed_config_file}" && ! -L "${managed_config_file}" ]] ||
    die "APACHE_CONFIG_BACKUP_FAILED: managed Apache configuration is missing or unsafe."
  [[ -f "${state_dir}/installed.json" && ! -L "${state_dir}/installed.json" &&
    ! -L "${install_parameters_file}" &&
    ( ! -e "${install_parameters_file}" || -f "${install_parameters_file}" ) ]] ||
    die "APACHE_CONFIG_BACKUP_FAILED: Apache ownership state is unsafe."
  [[ ! -L "${unit_file}" && ( ! -e "${unit_file}" || -f "${unit_file}" ) ]] ||
    die "APACHE_CONFIG_BACKUP_FAILED: Apache service unit is unsafe."
  staging="$(mktemp -d "${state_dir}/.apache-rollback.XXXXXX")"
  stat -c '%d:%i' -- "${install_dir}" >"${staging}/install-inode"
  cp -a -- "${config_file}" "${staging}/httpd.conf"
  cp -a -- "${managed_config_file}" "${staging}/oneinstack.conf"
  cp -a -- "${state_dir}/installed.json" "${staging}/installed.json"
  [[ ! -f "${install_parameters_file}" ]] || cp -a -- "${install_parameters_file}" "${staging}/install-parameters"
  [[ ! -f "${unit_file}" ]] || cp -a -- "${unit_file}" "${staging}/service.unit"
  apache_service_active && : >"${staging}/was-active" || true
  apache_service_enabled && : >"${staging}/was-enabled" || true
  : >"${staging}/path-acl-added"
  : >"${staging}/configure-only"
  : >"${staging}/started"
  [[ ! -d "${rollback_dir}" ]] || rmdir -- "${rollback_dir}"
  mv -T -- "${staging}" "${rollback_dir}"
}

apache_restore_configuration_snapshot() {
  [[ -f "${rollback_dir}/configure-only" && -f "${rollback_dir}/started" &&
    -f "${rollback_dir}/install-inode" &&
    -f "${rollback_dir}/httpd.conf" && ! -L "${rollback_dir}/httpd.conf" &&
    -f "${rollback_dir}/oneinstack.conf" && ! -L "${rollback_dir}/oneinstack.conf" &&
    -f "${rollback_dir}/installed.json" && ! -L "${rollback_dir}/installed.json" &&
    -f "${transaction_path_acl_file}" ]] ||
    die "APACHE_ROLLBACK_INCOMPLETE: Apache configuration snapshot is incomplete."
  [[ -d "${install_dir}" && ! -L "${install_dir}" &&
    "$(stat -c '%d:%i' -- "${install_dir}")" == "$(cat "${rollback_dir}/install-inode")" ]] ||
    die "APACHE_ROLLBACK_OWNERSHIP_UNCERTAIN: Apache installation directory changed; preserving it."
  [[ -f "${config_file}" && ! -L "${config_file}" &&
    -f "${managed_config_file}" && ! -L "${managed_config_file}" ]] ||
    die "APACHE_ROLLBACK_OWNERSHIP_UNCERTAIN: Apache configuration path changed; preserving it."
  [[ ! -L "${state_dir}/installed.json" &&
    ! -L "${install_parameters_file}" ]] ||
    die "APACHE_ROLLBACK_OWNERSHIP_UNCERTAIN: Apache ownership state changed; preserving it."
  [[ ! -L "${unit_file}" && ( ! -e "${unit_file}" || -f "${unit_file}" ) ]] ||
    die "APACHE_ROLLBACK_OWNERSHIP_UNCERTAIN: Apache service unit changed; preserving it."
  cp -a -- "${rollback_dir}/httpd.conf" "${config_file}"
  cp -a -- "${rollback_dir}/oneinstack.conf" "${managed_config_file}"
  cp -a -- "${rollback_dir}/installed.json" "${state_dir}/installed.json"
  if [[ -f "${rollback_dir}/install-parameters" ]]; then
    cp -a -- "${rollback_dir}/install-parameters" "${install_parameters_file}"
  else
    rm -f -- "${install_parameters_file}"
  fi
  if [[ -f "${rollback_dir}/service.unit" ]]; then
    cp -a -- "${rollback_dir}/service.unit" "${unit_file}"
  else
    rm -f -- "${unit_file}"
  fi
  systemctl daemon-reload
  apache_restore_transaction_acl
  apache_restore_created_paths
  if [[ -f "${rollback_dir}/was-enabled" ]]; then
    systemctl enable "${service_name}.service"
  else
    systemctl disable "${service_name}.service" 2>/dev/null || true
  fi
  if [[ -f "${rollback_dir}/was-active" ]]; then
    systemctl restart "${service_name}.service"
    apache_wait_service
    apache_verify_runtime
  else
    systemctl stop "${service_name}.service" 2>/dev/null || true
    if apache_service_active; then
      die "APACHE_ROLLBACK_FAILED: Apache remained active after restore."
    fi
  fi
  return 0
}

apache_php_binary_available() {
  [[ -x /usr/local/php/bin/php || -x /usr/bin/php ]]
}

apache_php_runtime_available_for_socket() {
  local socket_path="$1"
  [[ -S "${socket_path}" ]] && apache_php_binary_available
}

apache_php_runtime_available() {
  apache_php_runtime_available_for_socket "${php_fpm_socket}"
}

apache_check_prerequisites() {
  local command_name
  for command_name in awk basename cat chmod chown cmp cp curl cut date df dirname find getconf getent grep groupadd head id install mktemp mv ps readlink realpath rm rmdir runuser sed sha256sum sleep sort ss stat systemctl tac tar uname useradd; do
    require_command "${command_name}"
  done
  case "${package_manager}" in
    apt) require_command apt-get; require_command dpkg; require_command dpkg-query ;;
    dnf|yum) require_command "${package_manager}"; require_command rpm ;;
    zypper) require_command zypper ;;
  esac
  apache_check_dependency_repository
}

# yum 3 returns exit 1 for a local RPM transaction with no work to do.
# Skip that transaction only when every exact package identity, including its
# epoch and architecture, is already present in the actual RPM database.
apache_offline_rpms_installed() {
  local installed_identities package_file required_identity
  installed_identities="$(rpm -qa --qf '%{NAME}-%{EPOCH}:%{VERSION}-%{RELEASE}.%{ARCH}\n')" || return 1
  for package_file in "$@"; do
    required_identity="$(rpm -qp --qf '%{NAME}-%{EPOCH}:%{VERSION}-%{RELEASE}.%{ARCH}\n' "${package_file}" 2>/dev/null)" || return 1
    [[ -n "${required_identity}" ]] && grep -Fxq -- "${required_identity}" <<<"${installed_identities}" || return 1
  done
  return 0
}

apache_install_dependencies() {
  local package_dir repository_id=""
  local -a package_files=() package_install_args=(-y)
  if [[ "${install_mode}" == offline ]]; then
    package_dir="${offline_package_path}/packages/${os_id}/${os_version}/${host_architecture}"
    case "${package_manager}" in
      apt)
        mapfile -t package_files < <(find "${package_dir}" -maxdepth 1 -type f -name '*.deb' -print | sort)
        ((${#package_files[@]} > 0)) || die "Offline Apache dependency packages are missing."
        dpkg -i "${package_files[@]}" || DEBIAN_FRONTEND=noninteractive apt-get -y --no-download -f install
        ;;
      dnf|yum)
        mapfile -t package_files < <(find "${package_dir}" -maxdepth 1 -type f -name '*.rpm' -print | sort)
        ((${#package_files[@]} > 0)) || die "Offline Apache dependency packages are missing."
        if [[ "${package_manager}" == yum && "${os_id}" == centos && "${os_major}" == 7 ]] &&
          apache_offline_rpms_installed "${package_files[@]}"; then
          emit_progress 20 dependencies_present "All exact offline RPM dependencies are already installed"
          return 0
        fi
        "${package_manager}" --disablerepo='*' --cacheonly install -y "${package_files[@]}"
        ;;
      zypper)
        mapfile -t package_files < <(find "${package_dir}" -maxdepth 1 -type f -name '*.rpm' -print | sort)
        ((${#package_files[@]} > 0)) || die "Offline Apache dependency packages are missing."
        zypper --non-interactive --no-refresh --no-remote --no-gpg-checks install --allow-unsigned-rpm "${package_files[@]}"
        ;;
    esac
    return 0
  fi
  case "${package_manager}" in
    apt)
      DEBIAN_FRONTEND=noninteractive apt-get update
      DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends acl build-essential ca-certificates curl gzip libexpat1-dev libnghttp2-dev libpcre2-dev libssl-dev libtool libxml2-dev pkg-config tar zlib1g-dev
      ;;
    dnf|yum)
      if [[ "${package_manager}" == dnf ]] && ! rpm -q libnghttp2-devel >/dev/null 2>&1; then
        repository_id="$(apache_dependency_repository_id || true)"
        if [[ -n "${repository_id}" ]]; then
          apache_dependency_repository_available "${repository_id}" ||
            apache_dependency_repository_error "${repository_id}"
          package_install_args+=("--enablerepo=${repository_id}")
        fi
      fi
      if ! "${package_manager}" install "${package_install_args[@]}" \
        acl gcc gcc-c++ make ca-certificates curl expat-devel gzip libnghttp2-devel libtool \
        libxml2-devel openssl-devel pcre2-devel pkgconfig tar zlib-devel; then
        if [[ -n "${repository_id}" ]] && ! rpm -q libnghttp2-devel >/dev/null 2>&1; then
          apache_dependency_repository_error "${repository_id}"
        fi
        die "APACHE_DEPENDENCY_INSTALL_FAILED: Apache build dependencies could not be installed. Check the configured ${package_manager} repositories and network connectivity."
      fi
      ;;
    zypper)
      zypper --non-interactive refresh
      zypper --non-interactive install --no-recommends acl gcc gcc-c++ make ca-certificates curl gzip libexpat-devel libnghttp2-devel libopenssl-devel libpcre2-devel libtool libxml2-devel pkg-config tar zlib-devel
      ;;
  esac
}

apache_fetch_artifact() {
  local filename="$1" url="$2" sha256="$3" destination="$4" source_file cache_dir partial
  if [[ "${install_mode}" == offline ]]; then
    source_file="$(apache_bundle_file "${filename}")"
    apache_verify_bundle_file "${source_file}" || die "Offline Apache Bundle checksum mismatch: ${filename}"
  else
    cache_dir="/var/cache/oneinstack/sources/apache"
    source_file="${cache_dir}/${filename}"
    install -d -m 0750 -- "${cache_dir}"
    if [[ -f "${source_file}" ]] && ! printf '%s  %s\n' "${sha256}" "${source_file}" | sha256sum --check --status; then
      rm -f -- "${source_file}"
    fi
    if [[ ! -f "${source_file}" ]]; then
      partial="${source_file}.part"
      rm -f -- "${partial}"
      curl --proto '=https' --tlsv1.2 --fail --location --retry 3 --connect-timeout 20 --output "${partial}" "${url}"
      printf '%s  %s\n' "${sha256}" "${partial}" | sha256sum --check --status || die "${filename} checksum mismatch."
      mv -- "${partial}" "${source_file}"
    fi
  fi
  printf '%s  %s\n' "${sha256}" "${source_file}" | sha256sum --check --status || die "${filename} checksum mismatch."
  cp -- "${source_file}" "${destination}"
}

apache_prepare_sources() {
  local source_dir apr_dir apr_util_dir nghttp2_dir
  install -d -m 0755 -- /usr/local/src
  work_dir="$(mktemp -d /usr/local/src/oneinstack-apache.XXXXXX)"
  trap 'rm -rf -- "${work_dir}"' EXIT
  install -d -m 0755 -- "${work_dir}/archives"
  apache_fetch_artifact "${source_archive}" "${source_url}" "${source_sha256}" "${work_dir}/archives/${source_archive}"
  apache_fetch_artifact "${apr_archive}" "${apr_url}" "${apr_sha256}" "${work_dir}/archives/${apr_archive}"
  apache_fetch_artifact "${apr_util_archive}" "${apr_util_url}" "${apr_util_sha256}" "${work_dir}/archives/${apr_util_archive}"
  apache_fetch_artifact "${nghttp2_archive}" "${nghttp2_url}" "${nghttp2_sha256}" "${work_dir}/archives/${nghttp2_archive}"
  tar -xzf "${work_dir}/archives/${source_archive}" -C "${work_dir}"
  tar -xzf "${work_dir}/archives/${apr_archive}" -C "${work_dir}"
  tar -xzf "${work_dir}/archives/${apr_util_archive}" -C "${work_dir}"
  tar -xzf "${work_dir}/archives/${nghttp2_archive}" -C "${work_dir}"
  source_dir="${work_dir}/httpd-2.4.71"
  apr_dir="${work_dir}/apr-1.7.6"
  apr_util_dir="${work_dir}/apr-util-1.6.6"
  nghttp2_dir="${work_dir}/nghttp2-1.68.1"
  [[ -d "${source_dir}" && -d "${apr_dir}" && -d "${apr_util_dir}" && -d "${nghttp2_dir}" ]] || die "Apache source Bundle has an unexpected archive layout."
  rm -rf -- "${source_dir}/srclib/apr" "${source_dir}/srclib/apr-util"
  mv -- "${apr_dir}" "${source_dir}/srclib/apr"
  mv -- "${apr_util_dir}" "${source_dir}/srclib/apr-util"
  printf '%s\n' "${source_dir}" >"${work_dir}/source-dir"
  printf '%s\n' "${nghttp2_dir}" >"${work_dir}/nghttp2-dir"
}

apache_build_sources() {
  local source_dir nghttp2_dir build_jobs
  source_dir="$(sed -n '1p' "${work_dir}/source-dir")"
  nghttp2_dir="$(sed -n '1p' "${work_dir}/nghttp2-dir")"
  export PKG_CONFIG_PATH="${install_dir}/lib/pkgconfig${PKG_CONFIG_PATH:+:${PKG_CONFIG_PATH}}"
  emit_progress 38 build_nghttp2 "Building verified nghttp2 dependency"
  (cd "${nghttp2_dir}" && ./configure --prefix="${install_dir}" --enable-lib-only --disable-python-bindings && make -j"$(getconf _NPROCESSORS_ONLN 2>/dev/null || echo 1)" && make install)
  emit_progress 52 configure_apache_source "Configuring Apache event MPM and PHP-FPM modules"
  build_jobs="$(getconf _NPROCESSORS_ONLN 2>/dev/null || echo 1)"
  [[ "${build_jobs}" =~ ^[1-9][0-9]*$ ]] || build_jobs=1
  (cd "${source_dir}" && ./configure --prefix="${install_dir}" --with-included-apr --with-mpm=event --enable-mpms-shared=all --enable-mods-shared=most --enable-so --enable-rewrite --enable-proxy --enable-proxy-fcgi --enable-ssl --enable-http2 --enable-headers --enable-expires --enable-deflate --enable-status --with-nghttp2="${install_dir}" LDFLAGS="-Wl,-rpath,${install_dir}/lib" && make -j"${build_jobs}" && make install)
  [[ -x "${install_dir}/bin/httpd" ]] || die "Apache binary was not installed."
}

apache_atomic_write() {
  local target="$1" mode="$2" temporary
  temporary="$(mktemp "${target}.XXXXXX")"
  cat >"${temporary}"
  chmod "${mode}" "${temporary}"
  chown root:"${run_group}" "${temporary}" 2>/dev/null || true
  mv -f -- "${temporary}" "${target}"
}

apache_rewrite_listen() {
  local temporary
  temporary="$(mktemp "${config_file}.XXXXXX")"
  awk -v port="${apache_port}" 'BEGIN { replaced=0 } /^[[:space:]]*Listen[[:space:]]+/ && replaced == 0 { print "Listen " port; replaced=1; next } { print } END { if (replaced == 0) print "Listen " port }' "${config_file}" >"${temporary}"
  chmod --reference="${config_file}" "${temporary}"
  chown --reference="${config_file}" "${temporary}"
  mv -f -- "${temporary}" "${config_file}"
}

apache_module_loaded() {
  local module="$1"
  grep -Eq "^[[:space:]]*LoadModule[[:space:]]+${module}[[:space:]]+" "${config_file}" 2>/dev/null
}

apache_render_managed_config() {
  local output="$1" target_port="$2" target_workers="$3" target_keepalive="$4"
  local target_socket="$5" target_root="$6" target_logs="$7" module line
  local phpmyadmin_alias_target="" phpmyadmin_alias_config="" candidate phpmyadmin_default_route=false
  for candidate in "${target_root}/default/phpMyAdmin" "${target_root}/default/phpmyadmin"; do
    if [[ -f "${candidate}/index.php" ]]; then
      phpmyadmin_default_route=true
      break
    fi
  done
  if [[ "${phpmyadmin_default_route}" != true ]]; then
    for candidate in "${target_root}/phpMyAdmin" "${target_root}/phpmyadmin" /usr/share/phpmyadmin; do
      if [[ -f "${candidate}/index.php" ]]; then
        phpmyadmin_alias_target="${candidate}"
        break
      fi
    done
  fi
  if [[ -n "${phpmyadmin_alias_target}" ]]; then
    phpmyadmin_alias_config="    Alias /phpMyAdmin ${phpmyadmin_alias_target}
    <Directory \"${phpmyadmin_alias_target}\">
        Options FollowSymLinks
        AllowOverride All
        Require all granted
    </Directory>"
  fi
  : >"${output}"
  for module in proxy_module proxy_fcgi_module rewrite_module headers_module alias_module; do
    apache_module_loaded "${module}" && continue
    case "${module}" in
      proxy_module) line='LoadModule proxy_module modules/mod_proxy.so' ;;
      proxy_fcgi_module) line='LoadModule proxy_fcgi_module modules/mod_proxy_fcgi.so' ;;
      rewrite_module) line='LoadModule rewrite_module modules/mod_rewrite.so' ;;
      headers_module) line='LoadModule headers_module modules/mod_headers.so' ;;
      alias_module) line='LoadModule alias_module modules/mod_alias.so' ;;
    esac
    printf '%s\n' "${line}" >>"${output}"
  done
  cat >>"${output}" <<EOF
ServerName 127.0.0.1:${target_port}
DocumentRoot "${target_root}/default"
<Directory "${target_root}/default">
    Options FollowSymLinks
    AllowOverride All
    Require all granted
</Directory>
DirectoryIndex index.html index.php
KeepAlive On
KeepAliveTimeout ${target_keepalive}
MaxRequestWorkers ${target_workers}
<FilesMatch "\\.php$">
    SetHandler "proxy:unix:${target_socket}|fcgi://localhost/"
</FilesMatch>
ErrorLog "${target_logs}/apache-error.log"
CustomLog "${target_logs}/apache-access.log" combined
<VirtualHost *:${target_port}>
    ServerName 127.0.0.1
    DocumentRoot "${target_root}/default"
    <Directory "${target_root}/default">
        Options FollowSymLinks
        AllowOverride All
        Require all granted
    </Directory>
    DirectoryIndex index.html index.php
    <FilesMatch "\\.php$">
        SetHandler "proxy:unix:${target_socket}|fcgi://localhost/"
    </FilesMatch>
${phpmyadmin_alias_config}
    ErrorLog "${target_logs}/apache-probe-error.log"
    CustomLog "${target_logs}/apache-probe-access.log" combined
</VirtualHost>
EOF
}

apache_ensure_vhost_include() {
  local include_line="IncludeOptional ${web_vhost_root}/apache/*.conf" temporary
  grep -Fqx -- "${include_line}" "${config_file}" 2>/dev/null && return 0
  temporary="$(mktemp "${config_file}.XXXXXX")"
  awk -v include_line="${include_line}" '
    BEGIN { found = 0 }
    { print; if ($0 == include_line) found = 1 }
    END { if (!found) print include_line }
  ' "${config_file}" >"${temporary}"
  chmod --reference="${config_file}" "${temporary}"
  chown --reference="${config_file}" "${temporary}"
  mv -f -- "${temporary}" "${config_file}"
}

apache_ensure_managed_include() {
  local include_line="IncludeOptional ${managed_config_file}" temporary
  grep -Fqx -- "${include_line}" "${config_file}" 2>/dev/null && return 0
  temporary="$(mktemp "${config_file}.XXXXXX")"
  awk -v include_line="${include_line}" '
    BEGIN { found = 0 }
    { print; if ($0 == include_line) found = 1 }
    END { if (!found) print include_line }
  ' "${config_file}" >"${temporary}"
  chmod --reference="${config_file}" "${temporary}"
  chown --reference="${config_file}" "${temporary}"
  mv -f -- "${temporary}" "${config_file}"
}

apache_rewrite_identity() {
  local temporary
  temporary="$(mktemp "${config_file}.XXXXXX")"
  awk -v target_user="${run_user}" -v target_group="${run_group}" '
    BEGIN { user_done = 0; group_done = 0 }
    /^[[:space:]]*User[[:space:]]+/ && user_done == 0 { print "User " target_user; user_done = 1; next }
    /^[[:space:]]*Group[[:space:]]+/ && group_done == 0 { print "Group " target_group; group_done = 1; next }
    { print }
    END {
      if (user_done == 0) print "User " target_user
      if (group_done == 0) print "Group " target_group
    }
  ' "${config_file}" >"${temporary}"
  chmod --reference="${config_file}" "${temporary}"
  chown --reference="${config_file}" "${temporary}"
  mv -f -- "${temporary}" "${config_file}"
}

apache_remove_vhost_include() {
  local include_line="IncludeOptional ${web_vhost_root}/apache/*.conf" temporary
  [[ -f "${config_file}" ]] || return 0
  grep -Fqx -- "${include_line}" "${config_file}" 2>/dev/null || return 0
  temporary="$(mktemp "${config_file}.XXXXXX")"
  awk -v include_line="${include_line}" '$0 != include_line { print }' "${config_file}" >"${temporary}"
  chmod --reference="${config_file}" "${temporary}"
  chown --reference="${config_file}" "${temporary}"
  mv -f -- "${temporary}" "${config_file}"
}

apache_remove_managed_include() {
  local include_line="IncludeOptional ${managed_config_file}" temporary
  [[ -f "${config_file}" ]] || return 0
  grep -Fqx -- "${include_line}" "${config_file}" 2>/dev/null || return 0
  temporary="$(mktemp "${config_file}.XXXXXX")"
  awk -v include_line="${include_line}" '$0 != include_line { print }' "${config_file}" >"${temporary}"
  chmod --reference="${config_file}" "${temporary}"
  chown --reference="${config_file}" "${temporary}"
  mv -f -- "${temporary}" "${config_file}"
}

apache_write_runtime_config() {
  local temporary
  install -d -m 0750 -- "${managed_config_dir}"
  temporary="$(mktemp "${managed_config_file}.XXXXXX")"
  apache_render_managed_config "${temporary}" "${apache_port}" "${max_request_workers:-256}" "${keepalive_timeout:-5}" "${php_fpm_socket}" "${web_root}" "${log_dir}"
  chmod 0640 "${temporary}"
  chown root:"${run_group}" "${temporary}" 2>/dev/null || true
  mv -f -- "${temporary}" "${managed_config_file}"
  apache_rewrite_listen
  apache_rewrite_identity
  apache_ensure_managed_include
  apache_ensure_vhost_include
}

apache_ensure_phpmyadmin_route() {
  local install_target="/data/wwwroot/phpMyAdmin" candidate target
  local installed=false
  for candidate in "${install_target}" /data/wwwroot/phpmyadmin "${web_root}/default/phpMyAdmin" "${web_root}/default/phpmyadmin" /usr/share/phpmyadmin; do
    if [[ -f "${candidate}/index.php" ]]; then
      installed=true
      break
    fi
  done
  if [[ "${installed}" != true ]]; then
    if [[ -f "${state_root}/phpmyadmin/installed.json" ]]; then
      printf 'WARNING: APACHE_PHPMYADMIN_INTEGRATION_PENDING: phpMyAdmin state exists, but index.php was not found. Apache installation will continue; phpMyAdmin access was not verified.\n' >&2
    fi
    return 0
  fi
  [[ -d "${install_target}" || -L "${install_target}" ]] || return 0
  for candidate in "${web_root}/default/phpMyAdmin" "${web_root}/default/phpmyadmin"; do
    if [[ -e "${candidate}" && ! -L "${candidate}" ]]; then
      [[ -f "${candidate}/index.php" ]] || die "PHPMA_PATH_CONFLICT: ${candidate} is not a valid phpMyAdmin directory."
      continue
    fi
    if [[ -L "${candidate}" ]]; then
      target="$(readlink -f -- "${candidate}" 2>/dev/null || true)"
      [[ -f "${target}/index.php" ]] || die "PHPMA_PATH_CONFLICT: ${candidate} does not resolve to a valid phpMyAdmin directory."
    else
      ln -s -- "${install_target}" "${candidate}"
      if [[ -f "${rollback_dir}/started" ]]; then
        printf '%s\t%s\n' "${candidate}" "${install_target}" >>"${rollback_dir}/created-phpmyadmin-links"
      fi
    fi
  done
}

apache_write_service_unit() {
  install -d -m 0755 -- /etc/systemd/system
  cat >"${unit_file}" <<EOF
[Unit]
Description=OneinStack Apache HTTP Server
After=network-online.target
Wants=network-online.target
[Service]
Type=simple
Environment=LD_LIBRARY_PATH=${install_dir}/lib
ExecStartPre=${install_dir}/bin/httpd -t -f ${config_file}
ExecStart=${install_dir}/bin/httpd -DFOREGROUND -f ${config_file}
ExecReload=${install_dir}/bin/httpd -k graceful -f ${config_file}
ExecStop=/bin/kill -TERM \$MAINPID
Restart=on-failure
RestartSec=3
TimeoutStartSec=60s
TimeoutStopSec=60s
PrivateTmp=true
LimitNOFILE=65535
[Install]
WantedBy=multi-user.target
EOF
  chmod 0644 "${unit_file}"
  systemctl daemon-reload
}

apache_service_exists() {
  service_unit_exists "${service_name}.service"
}

apache_service_active() { systemctl is-active --quiet "${service_name}.service"; }
apache_service_enabled() { systemctl is-enabled --quiet "${service_name}.service"; }

apache_wait_service() {
  local deadline=$((SECONDS + 180)) state
  while (( SECONDS < deadline )); do
    state="$(systemctl is-active "${service_name}.service" 2>/dev/null || true)"
    [[ "${state}" == active ]] && return 0
    [[ "${state}" == failed ]] && break
    sleep 1
  done
  systemctl status "${service_name}.service" --no-pager >&2 2>/dev/null || true
  die "${service_name}.service did not become active."
}

apache_listener_ready() {
  require_command ss
  [[ -n "$(ss -H -ltn "sport = :${apache_port}" 2>/dev/null)" ]]
}

apache_http_probe() {
  local status
  status="$(curl --proto '=http' --connect-timeout 5 --max-time 10 --silent --output /dev/null --write-out '%{http_code}' --header 'Host: 127.0.0.1' "http://127.0.0.1:${apache_port}/" || true)"
  [[ "${status}" =~ ^2[0-9][0-9]$ ]]
}

apache_php_probe() {
  local probe="${web_root}/default/.oneinstack-php-probe-${BASHPID}.php" output code body
  printf '%s\n' '<?php echo "oneinstack-php-ok";' >"${probe}" || return 1
  chown "${run_user}:${run_group}" "${probe}" 2>/dev/null || true
  output="$(curl --proto '=http' --connect-timeout 5 --max-time 10 --silent --output - --write-out $'\n%{http_code}' --header 'Host: 127.0.0.1' "http://127.0.0.1:${apache_port}/$(basename -- "${probe}")" || true)"
  rm -f -- "${probe}"
  code="${output##*$'\n'}"
  body="${output%$'\n'*}"
  [[ "${code}" =~ ^2[0-9][0-9]$ && "${body}" == *oneinstack-php-ok* ]]
}

apache_phpmyadmin_probe() {
  local status body
  apache_phpmyadmin_installed || return 0
  body="$(curl --proto '=http' --connect-timeout 5 --max-time 10 --silent --output - --write-out $'\n%{http_code}' --header 'Host: 127.0.0.1' "http://127.0.0.1:${apache_port}/phpMyAdmin/index.php" || true)"
  status="${body##*$'\n'}"
  body="${body%$'\n'*}"
  [[ "${status}" =~ ^2[0-9][0-9]$ && "${body}" =~ [Pp][Hh][Pp][Mm][Yy][Aa][Dd][Mm][Ii][Nn] ]]
}

apache_report_phpmyadmin_warning() {
  local message="$1"
  printf 'WARNING: %s\n' "${message}" >&2
  emit_progress 95 phpmyadmin_integration_pending "${message}"
}

apache_report_phpmyadmin_integration() {
  apache_phpmyadmin_installed || return 0
  if ! apache_php_runtime_available; then
    apache_report_phpmyadmin_warning "APACHE_PHPMYADMIN_INTEGRATION_PENDING: phpMyAdmin was detected, but PHP-FPM socket ${php_fpm_socket} is unavailable. Apache installation succeeded; phpMyAdmin access was not verified."
    return 0
  fi
  if ! apache_php_probe; then
    apache_report_phpmyadmin_warning "APACHE_PHPMYADMIN_INTEGRATION_PENDING: PHP-FPM is available, but Apache could not execute PHP through ${php_fpm_socket}. Apache installation succeeded; phpMyAdmin access was not verified."
    return 0
  fi
  if ! apache_phpmyadmin_probe; then
    apache_report_phpmyadmin_warning "APACHE_PHPMYADMIN_INTEGRATION_PENDING: PHP is available, but /phpMyAdmin/index.php did not pass the HTTP probe. Apache installation succeeded; phpMyAdmin access was not verified."
  fi
  return 0
}

apache_verify_runtime() {
  local actual configured_port deadline
  actual="$("${install_dir}/bin/httpd" -v 2>&1 | grep -Eo 'Apache/[0-9]+(\.[0-9]+){1,3}' | head -n1 | cut -d/ -f2)"
  [[ "${actual}" == "${software_version}" ]] || die "Apache runtime version ${actual:-unknown} does not match ${software_version}."
  "${install_dir}/bin/httpd" -t -f "${config_file}"
  apache_service_exists || die "${service_name}.service does not exist."
  apache_service_active || die "${service_name}.service is not active."
  configured_port="$(apache_runtime_port 2>/dev/null || true)"
  [[ "${configured_port}" =~ ^[0-9]+$ && "${configured_port}" -ge 1 && "${configured_port}" -le 65535 ]] || die "Apache Listen port cannot be determined from ${config_file}."
  apache_port="${configured_port}"
  deadline=$((SECONDS + 45))
  while (( SECONDS < deadline )); do
    if apache_service_active && [[ -n "$(apache_target_process_pids)" ]] &&
      apache_listener_ready && apache_http_probe; then
      apache_report_phpmyadmin_integration
      return 0
    fi
    sleep 1
  done
  apache_service_active || die "Apache service is not active after runtime verification."
  [[ -n "$(apache_target_process_pids)" ]] || die "Apache target process is not running after runtime verification."
  apache_listener_ready || die "Apache is not listening on configured port ${apache_port}."
  apache_http_probe || die "Apache did not return HTTP 2xx on configured port ${apache_port}."
  apache_report_phpmyadmin_integration
}

apache_persist_install_parameters() {
  local temporary
  install -d -m 0750 -- "${state_dir}"
  temporary="$(mktemp "${state_dir}/.install-parameters.XXXXXX")"
  {
    printf 'PORT=%s\n' "${apache_port}"
    printf 'PHP_FPM_SOCKET=%s\n' "${php_fpm_socket}"
    printf 'INSTALL_DIR=%s\n' "${install_dir}"
    printf 'WEB_ROOT=%s\n' "${web_root}"
    printf 'LOG_DIR=%s\n' "${log_dir}"
    printf 'WEB_VHOST_ROOT=%s\n' "${web_vhost_root}"
    printf 'RUN_USER=%s\n' "${run_user}"
    printf 'RUN_GROUP=%s\n' "${run_group}"
  } >"${temporary}"
  chmod 0600 "${temporary}"
  mv -f -- "${temporary}" "${install_parameters_file}"
}

apache_write_state() {
  local temporary
  install -d -m 0750 -- "${state_dir}"
  temporary="$(mktemp "${state_dir}/.installed.json.XXXXXX")"
  printf '{"component":"apache","packageVersion":"%s","softwareVersion":"%s","runtimeVersion":"%s","port":"%s","phpFpmSocket":"%s","installDir":"%s","webRoot":"%s","logDir":"%s","webVhostRoot":"%s","runUser":"%s","runGroup":"%s"}\n' \
    "${package_version}" "${software_version}" "${software_version}" "${apache_port}" \
    "$(apache_json_escape "${php_fpm_socket}")" "$(apache_json_escape "${install_dir}")" \
    "$(apache_json_escape "${web_root}")" "$(apache_json_escape "${log_dir}")" \
    "$(apache_json_escape "${web_vhost_root}")" "${run_user}" "${run_group}" >"${temporary}"
  chmod 0640 "${temporary}"
  mv -f -- "${temporary}" "${state_dir}/installed.json"
}

apache_revision() {
  sha256sum "${config_file}" "${managed_config_file}" | sha256sum | awk '{print $1}'
}

apache_config_value() {
  local key="$1" fallback="$2" value
  if [[ ! -f "${managed_config_file}" ]]; then
    printf '%s' "${fallback}"
    return 0
  fi
  value="$(sed -nE "s/^[[:space:]]*${key}[[:space:]]+([0-9]+).*/\\1/p" "${managed_config_file}" | tail -n1)"
  printf '%s' "${value:-${fallback}}"
}

apache_runtime_port() {
  awk '$1 == "Listen" { value = $2; sub(/^.*:/, "", value); if (value ~ /^[0-9]+$/) { print value; exit } }' "${config_file}"
}

apache_validate_vhost_port_change() {
  local old_port="$1" new_port="$2" file
  [[ "${old_port}" == "${new_port}" ]] && return 0
  [[ -d "${web_vhost_root}/apache" ]] || return 0
  while IFS= read -r -d '' file; do
    if grep -Eq '^[[:space:]]*<VirtualHost[[:space:]]+(\*|\[[^]]+\]|[^[:space:]]+):'"${old_port}"'([[:space:]>]|$)' "${file}"; then
      die "PORT_CHANGE_REQUIRES_WEBSITE_REBIND: ${file} is bound to Apache port ${old_port}; update the website binding before changing Apache port to ${new_port}."
    fi
  done < <(find "${web_vhost_root}/apache" -maxdepth 1 -type f -name '*.conf' -print0 2>/dev/null)
}

apache_phpmyadmin_installed() {
  local candidate
  [[ -f "${state_root}/phpmyadmin/installed.json" ]] && return 0
  for candidate in /data/wwwroot/phpMyAdmin /data/wwwroot/phpmyadmin "${web_root}/default/phpMyAdmin" "${web_root}/default/phpmyadmin" /usr/share/phpmyadmin; do
    [[ -f "${candidate}/index.php" ]] && return 0
  done
  return 1
}

apache_snapshot_legacy_service() {
  local legacy_unit_path was_active=false was_enabled=false
  apache_legacy_installation_detected || return 0
  legacy_unit_path="$(apache_legacy_unit_path)" ||
    die "APACHE_LEGACY_MIGRATION_FAILED: the old httpd.service unit could not be located safely."
  apache_legacy_unit_is_unowned "${legacy_unit_path}" ||
    die "APACHE_LEGACY_MIGRATION_FAILED: the old httpd.service unit is package-owned and cannot be replaced automatically."
  systemctl is-active --quiet "${legacy_service}" 2>/dev/null && was_active=true || true
  systemctl is-enabled --quiet "${legacy_service}" 2>/dev/null && was_enabled=true || true
  apache_stop_target_processes
  systemctl is-active --quiet "${legacy_service}" 2>/dev/null &&
    die "APACHE_LEGACY_MIGRATION_FAILED: ${legacy_service} could not be stopped."
  [[ -z "$(apache_target_process_pids)" ]] ||
    die "APACHE_LEGACY_MIGRATION_FAILED: the old Apache process did not stop."
  systemctl disable "${legacy_service}" 2>/dev/null || true
  cp -a -- "${legacy_unit_path}" "${rollback_dir}/legacy-service.unit"
  printf '%s\n' "${legacy_unit_path}" >"${rollback_dir}/legacy-service.path"
  [[ "${was_active}" == true ]] && : >"${rollback_dir}/legacy-was-active"
  [[ "${was_enabled}" == true ]] && : >"${rollback_dir}/legacy-was-enabled"
  : >"${rollback_dir}/legacy-service"
  : >"${rollback_dir}/legacy-installation"
  rm -f -- "${legacy_unit_path}"
  systemctl daemon-reload
  emit_progress 18 migration.legacy.service "Preserved the old httpd.service before migrating Apache"
}

apache_snapshot_legacy_process() {
  local was_active=false
  [[ -n "$(apache_target_process_pids)" ]] || return 0
  was_active=true
  apache_stop_target_processes
  [[ -z "$(apache_target_process_pids)" ]] ||
    die "APACHE_LEGACY_MIGRATION_FAILED: the orphaned Apache process did not stop."
  [[ "${was_active}" == true ]] && : >"${rollback_dir}/legacy-was-active"
  : >"${rollback_dir}/legacy-process"
  : >"${rollback_dir}/legacy-installation"
  emit_progress 18 migration.legacy.process "Stopped an orphaned legacy Apache process before migrating Apache"
}

apache_migrate_legacy_vhosts() {
  [[ -f "${rollback_dir}/legacy-installation" ]] || return 0
  local source_root="${rollback_dir}/install/conf" target_root="${web_vhost_root}/apache"
  local relative source_dir target_dir source target
  local -a sources=()
  [[ -d "${target_root}" && ! -L "${target_root}" ]] || die "APACHE_PATH_UNSAFE: ${target_root} is not a real directory."
  shopt -s nullglob
  for relative in vhost vhosts sites-enabled; do
    source_dir="${source_root}/${relative}"
    [[ -d "${source_dir}" ]] || continue
    target_dir="${target_root}"
    sources=("${source_dir}"/*.conf)
    for source in "${sources[@]}"; do
      [[ -f "${source}" && ! -L "${source}" ]] || continue
      target="${target_dir}/$(basename -- "${source}")"
      if [[ -e "${target}" ]]; then
        cmp -s -- "${source}" "${target}" ||
          die "APACHE_LEGACY_VHOST_CONFLICT: ${target} already exists with different content."
        continue
      fi
      install -m 0640 -- "${source}" "${target}"
      printf '%s\n' "${target}" >>"${rollback_dir}/legacy-vhosts-created"
      sha256sum "${target}" >>"${rollback_dir}/legacy-vhosts-created.sha256"
      emit_progress 22 migration.legacy.vhost "Migrated legacy Apache vhost $(basename -- "${source}")"
    done
  done
  shopt -u nullglob
}

apache_snapshot_existing() {
  local fresh_install=false
  if [[ ! -e "${install_dir}" && ! -e "${unit_file}" ]] && ! apache_legacy_installation_detected; then
    fresh_install=true
  fi
  if [[ -d "${rollback_dir}" ]] && [[ -n "$(find "${rollback_dir}" -mindepth 1 -print -quit 2>/dev/null || true)" ]]; then
    die "APACHE_MIGRATION_PENDING: a previous Apache migration snapshot must be rolled back or completed first."
  fi
  if [[ "${fresh_install}" != true && ! -f "${state_dir}/installed.json" ]]; then
    apache_legacy_installation_detected ||
      die "APACHE_EXTERNAL_OWNERSHIP: ${install_dir} or ${unit_file} exists without OneinStack ownership state."
  fi
  rm -rf -- "${rollback_dir}"
  install -d -m 0700 -- "${rollback_dir}"
  : >"${rollback_dir}/started"
  [[ "${fresh_install}" != true ]] || : >"${rollback_dir}/fresh-install-intent"
  : >"${transaction_path_acl_file}"
  if [[ "${fresh_install}" == true ]]; then
    install -d -m 0755 -- "${install_dir}"
    stat -c '%d:%i' -- "${install_dir}" >"${rollback_dir}/fresh-install-inode"
    return 0
  fi
  if apache_legacy_service_matches_target; then
    apache_snapshot_legacy_service
  elif [[ ! -f "${state_dir}/installed.json" ]] && apache_legacy_target_process_detected; then
    # An owned running Apache belongs to the managed service. Snapshot its active
    # state below before stopping it; only unowned processes use legacy migration.
    apache_snapshot_legacy_process
  fi
  apache_service_active && : >"${rollback_dir}/was-active" || true
  systemctl is-enabled --quiet "${service_name}.service" && : >"${rollback_dir}/was-enabled" || true
  [[ -f "${rollback_dir}/legacy-installation" ]] || apache_stop_target_processes
  [[ ! -e "${unit_file}" ]] || cp -a -- "${unit_file}" "${rollback_dir}/service.unit"
  if [[ -e "${install_dir}" ]]; then
    mv -- "${install_dir}" "${rollback_dir}/install"
    : >"${rollback_dir}/install-moved"
  fi
  install -d -m 0755 -- "${install_dir}"
  stat -c '%d:%i' -- "${install_dir}" >"${rollback_dir}/replacement-install-inode"
  [[ ! -e "${state_dir}/installed.json" ]] || cp -a -- "${state_dir}/installed.json" "${rollback_dir}/installed.json"
  [[ ! -e "${install_parameters_file}" ]] || cp -a -- "${install_parameters_file}" "${rollback_dir}/install-parameters"
  : >"${rollback_dir}/owned"
}

apache_restore_snapshot() {
  [[ -f "${rollback_dir}/started" || -f "${rollback_dir}/owned" ]] || return 0
  if [[ -f "${rollback_dir}/fresh-install-intent" ]]; then
    if [[ -e "${install_dir}" ]]; then
      [[ -d "${install_dir}" && ! -L "${install_dir}" &&
        -f "${rollback_dir}/fresh-install-inode" &&
        "$(stat -c '%d:%i' -- "${install_dir}")" == "$(cat "${rollback_dir}/fresh-install-inode")" ]] ||
        die "APACHE_ROLLBACK_OWNERSHIP_UNCERTAIN: installation directory identity changed; preserving it."
    fi
    if [[ -e "${unit_file}" ]]; then
      grep -Fq -- "ExecStart=${install_dir}/bin/httpd -DFOREGROUND -f ${config_file}" "${unit_file}" ||
        die "APACHE_ROLLBACK_OWNERSHIP_UNCERTAIN: service unit changed; preserving it."
    fi
    apache_stop_target_processes
    apache_restore_transaction_acl
    [[ ! -e "${unit_file}" ]] || rm -f -- "${unit_file}"
    systemctl daemon-reload
    [[ ! -e "${install_dir}" ]] || rm -rf -- "${install_dir}"
    rm -f -- "${state_dir}/installed.json" "${install_parameters_file}"
    apache_restore_created_paths
    rm -rf -- "${rollback_dir}"
    return 0
  fi
  if [[ -e "${install_dir}" ]]; then
    [[ -d "${install_dir}" && ! -L "${install_dir}" &&
      -f "${rollback_dir}/replacement-install-inode" &&
      "$(stat -c '%d:%i' -- "${install_dir}")" == "$(cat "${rollback_dir}/replacement-install-inode")" ]] ||
      die "APACHE_ROLLBACK_OWNERSHIP_UNCERTAIN: replacement installation directory identity changed; preserving it."
  fi
  if [[ -e "${unit_file}" ]] &&
    ! grep -Fq -- "ExecStart=${install_dir}/bin/httpd -DFOREGROUND -f ${config_file}" "${unit_file}"; then
    [[ -f "${rollback_dir}/service.unit" ]] && cmp -s -- "${rollback_dir}/service.unit" "${unit_file}" ||
      die "APACHE_ROLLBACK_OWNERSHIP_UNCERTAIN: service unit changed; preserving it."
  fi
  apache_stop_target_processes
  if [[ -f "${rollback_dir}/install-moved" ]]; then
    rm -rf -- "${install_dir}"
    [[ ! -e "${rollback_dir}/install" ]] || mv -- "${rollback_dir}/install" "${install_dir}"
  fi
  if [[ -f "${rollback_dir}/legacy-vhosts-created" ]]; then
    while IFS= read -r migrated_vhost; do
      [[ -n "${migrated_vhost}" ]] || continue
      if [[ -f "${rollback_dir}/legacy-vhosts-created.sha256" ]] &&
        grep -F -- "  ${migrated_vhost}" "${rollback_dir}/legacy-vhosts-created.sha256" | sha256sum --check --status; then
        rm -f -- "${migrated_vhost}"
      fi
    done <"${rollback_dir}/legacy-vhosts-created"
  fi
  rm -f -- "${unit_file}"
  if [[ -f "${rollback_dir}/service.unit" ]]; then
    cp -a -- "${rollback_dir}/service.unit" "${unit_file}"
  fi
  systemctl daemon-reload
  if [[ -f "${rollback_dir}/legacy-service" ]]; then
    IFS= read -r legacy_unit_path <"${rollback_dir}/legacy-service.path"
    install -d -m 0755 -- "$(dirname -- "${legacy_unit_path}")"
    [[ -e "${legacy_unit_path}" ]] || cp -a -- "${rollback_dir}/legacy-service.unit" "${legacy_unit_path}"
    systemctl daemon-reload
    [[ -f "${rollback_dir}/legacy-was-enabled" ]] && systemctl enable "${legacy_service}" 2>/dev/null || true
    [[ -f "${rollback_dir}/legacy-was-active" ]] && systemctl start "${legacy_service}" 2>/dev/null || true
  elif [[ -f "${rollback_dir}/legacy-process" &&
    -f "${rollback_dir}/legacy-was-active" ]]; then
    if [[ -x "${install_dir}/bin/apachectl" ]]; then
      "${install_dir}/bin/apachectl" -k start >/dev/null 2>&1 || true
    elif [[ -x "${install_dir}/bin/httpd" ]]; then
      "${install_dir}/bin/httpd" -k start >/dev/null 2>&1 || true
    fi
  fi
  install -d -m 0750 -- "${state_dir}"
  rm -f -- "${state_dir}/installed.json" "${install_parameters_file}"
  [[ ! -e "${rollback_dir}/installed.json" ]] || cp -a -- "${rollback_dir}/installed.json" "${state_dir}/installed.json"
  [[ ! -e "${rollback_dir}/install-parameters" ]] || cp -a -- "${rollback_dir}/install-parameters" "${install_parameters_file}"
  if [[ -f "${rollback_dir}/was-enabled" ]]; then
    systemctl enable "${service_name}.service" 2>/dev/null || true
  else
    systemctl disable "${service_name}.service" 2>/dev/null || true
  fi
  if [[ -f "${rollback_dir}/was-active" ]]; then
    apache_start_service "${service_name}.service"
  else
    systemctl stop "${service_name}.service" 2>/dev/null || true
  fi
  apache_restore_transaction_acl
  apache_restore_created_paths
  rm -rf -- "${rollback_dir}"
}

apache_remove_new_install() {
  [[ -f "${rollback_dir}/fresh-install-inode" ]] || return 0
  apache_restore_snapshot
}

apache_commit_snapshot() {
  if [[ -f "${rollback_dir}/legacy-installation" ]]; then
    local legacy_backup_dir="${config_backup_root}/legacy-$(date -u +%Y%m%dT%H%M%SZ)-$$"
    install -d -m 0750 -- "${config_backup_root}"
    install -d -m 0700 -- "${legacy_backup_dir}"
    [[ ! -d "${rollback_dir}/install/conf" ]] || cp -a -- "${rollback_dir}/install/conf" "${legacy_backup_dir}/apache-conf"
    [[ ! -f "${rollback_dir}/legacy-service.unit" ]] || cp -a -- "${rollback_dir}/legacy-service.unit" "${legacy_backup_dir}/httpd.service"
    printf 'source_service=%s\nsource_install=%s\n' "${legacy_service}" "${install_dir}" >"${legacy_backup_dir}/metadata"
    emit_progress 95 migration.legacy.committed "Migrated the old Apache installation to ${service_name}.service; legacy configuration was preserved"
  fi
  rm -rf -- "${rollback_dir}"
}

apache_prepare_runtime() {
  local current_port
  max_request_workers="${ONEINSTACK_CONFIG_MAX_REQUEST_WORKERS:-$(apache_config_value MaxRequestWorkers 256)}"
  keepalive_timeout="${ONEINSTACK_CONFIG_KEEPALIVE_TIMEOUT:-$(apache_config_value KeepAliveTimeout 5)}"
  current_port="$(apache_runtime_port 2>/dev/null || true)"
  [[ -z "${current_port}" || "${ONEINSTACK_PARAMETER_PORT_EXPLICIT:-false}" == true ]] || apache_port="${current_port}"
  apache_ensure_account
  apache_prepare_runtime_directory "${web_root}" 0755 "${run_user}:${run_group}"
  apache_prepare_runtime_directory "${web_root}/default" 0755 "${run_user}:${run_group}"
  apache_prepare_runtime_directory "${log_dir}" 0750 "${run_user}:${run_group}"
  apache_prepare_runtime_directory "${web_vhost_root}/apache" 0750 ""
  install -d -m 0750 -- "${managed_config_dir}"
  if [[ ! -e "${web_root}/default/index.html" && ! -L "${web_root}/default/index.html" &&
    ! -e "${web_root}/default/index.php" && ! -L "${web_root}/default/index.php" ]]; then
    printf '%s\n' '<!doctype html><title>OneinStack Apache</title>' >"${web_root}/default/index.html"
    chmod 0644 -- "${web_root}/default/index.html"
    sha256sum "${web_root}/default/index.html" >"${rollback_dir}/created-index.sha256"
  fi
  apache_grant_runtime_traversal "${web_root}/default"
  apache_grant_runtime_traversal "$(dirname -- "${log_dir}")"
  ensure_runtime_directory_write "${run_user}" "${log_dir}" "LOG_DIR"
  apache_grant_runtime_traversal "${web_vhost_root}/apache"
  runtime_access_as "${run_user}" -r "${web_root}/default" ||
    die "APACHE_PATH_PERMISSION_DENIED: ${run_user} cannot read the default website directory."
  runtime_access_as "${run_user}" -w "${log_dir}" ||
    die "APACHE_PATH_PERMISSION_DENIED: ${run_user} cannot write the log directory."
  [[ -f "${config_file}" ]] || die "Apache main configuration is missing."
  apache_migrate_legacy_vhosts
  apache_write_runtime_config
  apache_ensure_phpmyadmin_route
  apache_write_service_unit
  "${install_dir}/bin/httpd" -t -f "${config_file}"
}

validate_inputs() { apache_validate_inputs; }
check_host() { apache_detect_host; }
check_component_prerequisites() { apache_check_prerequisites; }
verify_installed() { apache_verify_runtime; }
service_active() { apache_service_active; }
prepare_web_service_unit() { apache_write_service_unit; }
write_state() { apache_write_state; }
persist_install_parameters() { apache_persist_install_parameters; }

runtime_access_as() {
  local access_user="$1" access_mode="$2" access_path="$3"
  case "${access_mode}" in -r|-w|-x) ;; *) die "Unsupported runtime access check: ${access_mode}." ;; esac
  # Bash checks effective access, including named ACLs and supplementary groups.
  # Pass paths as arguments; ignore startup files and exported shell functions.
  runuser -u "${access_user}" -- /bin/bash --noprofile --norc -p -c \
    'builtin test "$1" "$2"' -- "${access_mode}" "${access_path}"
}
