#!/usr/bin/env bash
set -Eeuo pipefail
source "$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/common.sh"
require_root
validate_inputs
check_host
if [[ -d "${rollback_dir}" ]]; then nginx_security_assert_point; fi
nginx_security_trap
nginx_security_source_identity
emit_progress 10 validate_config "正在验证 Nginx 配置"
"${install_dir}/sbin/nginx" -t
verify_runtime_permissions
emit_progress 55 verify_version "正在核对 Nginx 版本"
"${install_dir}/sbin/nginx" -v 2>&1 | grep -Fq "nginx/${software_version}"
if nginx_security_originally_stopped; then
  ! nginx_is_running || die "NGINX_ACTIVE_STATE_CHANGED: originally stopped service became active."
else
  nginx_security_live
configured_port="$(configured_default_site_port "${install_dir}/conf/conf.d/default.conf" || true)"
if [[ "${ONEINSTACK_PARAMETER_NGINX_PORT_EXPLICIT:-false}" == "true" ]]; then
  [[ -z "${configured_port}" || "${configured_port}" == "${nginx_port}" ]] ||
    die "Nginx default site listens on port ${configured_port}, but requested port is ${nginx_port}."
elif [[ -n "${configured_port}" ]]; then
  nginx_port="${configured_port}"
fi
require_command ss
listener="$(ss -H -ltnp "sport = :${nginx_port}" 2>/dev/null || true)"
[[ -n "${listener}" ]] || die "Nginx is not listening on configured port ${nginx_port}."
nginx_security_listener_owner "${listener}"
require_command curl
http_status="$(curl --proto '=http' --connect-timeout 5 --max-time 10 --silent --show-error \
  --output /dev/null --write-out '%{http_code}' "http://127.0.0.1:${nginx_port}/" || true)"
[[ "${http_status}" =~ ^2[0-9][0-9]$ ]] ||
  die "Nginx did not return an HTTP 2xx response on configured port ${nginx_port}."
if [[ -S "${php_fpm_socket}" ]]; then
  check_php_socket_access "${run_user}" "${run_group}"
  php_probe="$(mktemp --suffix=.php "${web_root}/default/.oneinstack-php-probe-XXXXXXXX")"
  # Probe cleanup is owned by the action EXIT handler.
  printf '%s\n' '<?php echo "oneinstack-php-ok";' >"${php_probe}"
  # PHP-FPM may run as a different user from the Nginx worker.
  chmod 0644 "${php_probe}"
  php_status="$(curl --proto '=http' --connect-timeout 5 --max-time 10 --silent --show-error \
    --output - --write-out $'\n%{http_code}' "http://127.0.0.1:${nginx_port}/$(basename -- "${php_probe}")" || true)"
  php_http_status="${php_status##*$'\n'}"
  php_body="${php_status%$'\n'*}"
  [[ "${php_http_status}" =~ ^2[0-9][0-9]$ && "${php_body}" == "oneinstack-php-ok" ]] ||
    die "Nginx PHP dynamic probe returned HTTP ${php_http_status} through ${php_fpm_socket}."
  rm -f -- "${php_probe}"
fi
fi
if [[ -d "${rollback_dir}" ]]; then nginx_security_assert_point; fi
commit_external_nginx
emit_progress 90 finalize_state "正在确认 Nginx 安装状态"
if [[ -f "${state_dir}/pending-version" ]]; then
  mv -f -- "${state_dir}/pending-version" "${state_dir}/version"
else
  [[ -f "${state_dir}/version" && "$(<"${state_dir}/version")" == "${software_version}" ]] ||
    die "Nginx pending installation state is missing."
fi
nginx_security_finish_reinstall
if [[ "${ONEINSTACK_NGINX_MIGRATION:-false}" == true && -d "${rollback_dir}" ]]; then
  install -d -m 0700 -- "${state_dir}/recoveries"
  recovery="$(mktemp -d "${state_dir}/recoveries/migration-XXXXXXXX")"
  mv -- "${rollback_dir}" "${recovery}/snapshot"
  chmod 0700 "${recovery}"
else
  rm -rf -- "${rollback_dir}"
fi
emit_progress 100 verify_completed "Nginx 启动和健康检查通过"
echo "Nginx ${software_version} verification passed."
