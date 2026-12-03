#!/usr/bin/env bash
set -Eeuo pipefail
source "$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/common.sh"
require_root; validate_inputs
[[ "${lifecycle_action}" == "install" || "${lifecycle_action}" == "upgrade" ]] ||
  die_code INVALID_ACTION "PHP verify script received an invalid lifecycle action"
emit_progress 10 validate_config "正在验证 PHP-FPM 配置"
"${install_dir}/sbin/php-fpm" --test --fpm-config "${install_dir}/etc/php-fpm.conf"
emit_progress 35 service_status "正在检查 PHP-FPM 服务状态"
service_is_active || die_code SERVICE_NOT_READY "PHP-FPM is not running"
emit_progress 55 verify_version "正在核对 PHP 版本"
actual_version="$("${install_dir}/bin/php" -r 'echo PHP_VERSION;' 2>/dev/null || true)"
[[ "${actual_version}" == "${software_version}" ]] ||
  die_code RUNTIME_VERSION_DRIFT "The installed PHP runtime version does not match the requested exact version"
emit_progress 75 health_check "正在检查 PHP-FPM Socket"
wait_for_socket || die_code SERVICE_NOT_READY "PHP-FPM Unix socket did not become ready"
verify_runtime_permissions
verify_running_fpm
verify_session_security
if install_pool_requested; then
  pool_dump="$("${install_dir}/sbin/php-fpm" -tt --fpm-config "${install_dir}/etc/php-fpm.conf" 2>&1)" ||
    die_code VERIFY_FAILED "Unable to inspect active PHP-FPM pool configuration"
  for name in max_children start_servers min_spare_servers max_spare_servers; do
    expected_var="pm_${name}"
    actual="$(awk -v key="pm.${name}" '
      /NOTICE: / {
        sub(/^.*NOTICE:[[:space:]]*/, "")
        if ($0 ~ /^\[/) in_pool=($0 == "[www]")
        if (in_pool && $1 == key && $2 == "=") print $3
      }' <<<"${pool_dump}")"
    [[ "${actual}" == "${!expected_var}" ]] || die_code VERIFY_FAILED "PHP-FPM pool value mismatch: pm.${name}"
  done
fi
emit_progress 90 finalize_state "正在确认 PHP 安装状态"
pending_state=false
for state_name in version patch-version runtime-params; do
  [[ ! -e "${state_dir}/pending-${state_name}" ]] || pending_state=true
done
if [[ "${pending_state}" == "true" ]]; then
  for state_name in version patch-version runtime-params; do
    [[ -s "${state_dir}/pending-${state_name}" ]] ||
      die_code INSTALL_STATE_INCOMPLETE "PHP pending installation state is incomplete; preserve the rollback point and retry configuration"
  done
  for state_name in version patch-version runtime-params; do
    mv -f -- "${state_dir}/pending-${state_name}" "${state_dir}/${state_name}"
  done
  : >"${state_dir}/managed"
  finish_install_operation
else
  [[ -f "${state_dir}/managed" && -s "${state_dir}/runtime-params" &&
    "$(cat -- "${state_dir}/version" 2>/dev/null || true)" == "${software_version}" &&
    "$(cat -- "${state_dir}/patch-version" 2>/dev/null || true)" == "${patch_version}" ]] ||
    die_code INSTALL_STATE_INCOMPLETE "PHP has no complete committed installation state; retry configuration before verification"
fi
emit_progress 100 verify_completed "PHP-FPM 启动和健康检查通过"
echo "component=php"
echo "version=${actual_version}"
echo "version_line=${actual_version%.*}.x"
echo "runtime_state=verified"
echo "socket_state=ready"
