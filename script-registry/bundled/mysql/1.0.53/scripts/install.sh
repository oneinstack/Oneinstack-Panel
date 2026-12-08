#!/usr/bin/env bash
set -Eeuo pipefail
source "$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/common.sh"
require_root; validate_inputs; check_host
mysql_action_lock
mysql_tls_require_profile
mysql_tls_preflight_policy
mysql_new_transaction_guard
reject_immutable_runtime_changes
if [[ "${install_mode}" == "offline" ]]; then validate_offline_bundle; fi
emit_progress 5 install_dependencies "正在安装 MySQL 运行依赖"
install_dependencies
emit_progress 15 prepare_account "正在准备 MySQL 运行账户"
ensure_account
work_dir="$(mktemp -d /usr/local/src/oneinstack-mysql.XXXXXX)"
stage=""
cleanup_staging() {
  local directory
  for directory in "${stage:-}" "${work_dir}"; do
    [[ -n "${directory}" && -d "${directory}" && ! -L "${directory}" ]] || continue
    (mysql_assert_no_mount_tree "${directory}") || { printf 'WARNING: MySQL staging mount was preserved for review.\n' >&2; continue; }
    rm -rf --one-file-system -- "${directory}"
  done
}
trap cleanup_staging EXIT
archive="${work_dir}/mysql.tar.xz"
emit_progress 22 download "正在下载 MySQL 安装包"
download_verified "${archive}"
emit_progress 40 verify_checksum "MySQL 安装包校验完成"
emit_progress 48 extract "正在解压 MySQL 安装包"
[[ -d "$(dirname -- "${install_dir}")" ]] || install -d -m 0755 -- "$(dirname -- "${install_dir}")"
mysql_guard_control_path "$(dirname -- "${install_dir}")"
stage="$(mktemp -d "$(dirname -- "${install_dir}")/.oneinstack-mysql-stage.XXXXXX")"
chmod 0755 -- "${stage}"
[[ "$(stat -c '%d' -- "${stage}")" == "$(stat -c '%d' -- "$(dirname -- "${install_dir}")")" ]] || die "MYSQL_STAGE_FILESYSTEM_MISMATCH: Staging must share the target filesystem."
tar -xJf "${archive}" --strip-components=1 -C "${stage}"
[[ -x "${stage}/bin/mysqld" ]] || die "Staged mysqld binary is missing."
emit_progress 62 verify_runtime_dependencies "正在检查 MySQL 运行库依赖"
prepare_t64_aio_compat "${stage}"
mysql_stage_maintained_tls "${stage}"
require_command ldd
missing_libraries=""
for runtime_binary in mysqld mysql mysqladmin; do
  runtime_ldd_output="$(ldd "${stage}/bin/${runtime_binary}" 2>&1)" ||
    die "MySQL runtime dependencies could not be inspected for ${runtime_binary}."
  runtime_missing_libraries="$(awk '$2 == "=>" && $3 == "not" && $4 == "found" {print $1}' <<<"${runtime_ldd_output}")"
  [[ -z "${runtime_missing_libraries}" ]] || missing_libraries+="${runtime_missing_libraries}"$'\n'
done
missing_libraries="$(sort -u <<<"${missing_libraries}" | sed '/^$/d' | paste -sd, -)"
[[ -z "${missing_libraries}" ]] ||
  die "MySQL runtime libraries are missing after dependency installation: ${missing_libraries}."
mysql_tls_preflight_configuration "${stage}" true
mysql_assert_no_mount_tree "${stage}"
chown -R root:root "${stage}"
emit_progress 75 prepare_rollback "正在创建 MySQL 回滚点"
prepare_rollback
if [[ -f "${rollback_dir}/had-preserved-installation" ]]; then
  mysql_stage_preserved_imports "${stage}"
elif [[ -e "${rollback_dir}/install/mysql-files" || -L "${rollback_dir}/install/mysql-files" ]]; then
  [[ ! -e "${stage}/mysql-files" ]] || rmdir -- "${stage}/mysql-files"
  cp -a -- "${rollback_dir}/install/mysql-files" "${stage}/mysql-files"
fi
emit_progress 85 install_files "正在部署 MySQL 安装文件"
[[ -d "$(dirname -- "${install_dir}")" ]] || install -d -m 0755 -- "$(dirname -- "${install_dir}")"
mv -- "${stage}" "${install_dir}"
if [[ ! -e "${install_dir}/mysql-files" && ! -L "${install_dir}/mysql-files" ]]; then
  install -d -o "${run_user}" -g "${run_group}" -m 0750 -- "${install_dir}/mysql-files"
fi
mysql_record_pending
printf '%s\n' "${software_version}" >"${state_dir}/pending-v2-version"
mysql_record_pending
printf '%s\n' "${patch_version}" >"${state_dir}/pending-v2-patch-version"
mysql_record_pending
emit_progress 100 install_completed "MySQL 安装文件部署完成"
echo "MySQL ${patch_version} binaries installed."
