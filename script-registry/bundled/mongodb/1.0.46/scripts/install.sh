#!/usr/bin/env bash
set -Eeuo pipefail
source "$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/common.sh"

require_root; validate_inputs; reject_immutable_runtime_changes; require_no_pending_transaction; detect_host; select_source
validate_upgrade_direction
precheck_ownership
has_systemd || die "INIT_SYSTEM_UNSUPPORTED: MongoDB managed lifecycle requires systemd."
[[ "${install_mode}" != offline ]] || validate_offline_bundle
if managed_installation_present && [[ "$(<"${state_dir}/version")" == "${software_version}" && -r "${state_dir}/source-sha256" && "$(<"${state_dir}/source-sha256")" == "${server_sha256}" ]] &&
  [[ -r "${state_dir}/runtime-composition" && "$(<"${state_dir}/runtime-composition")" == "${mongosh_runtime_id}" &&
     -r "${state_dir}/runtime-sha256" && "$(<"${state_dir}/runtime-sha256")" == "${mongosh_sha256}" ]] &&
  validate_runtime_composition "${install_dir}"; then
  emit_progress 100 already_installed "MongoDB ${software_version} 已安装，跳过二进制替换"
  exit 0
fi
emit_progress 8 install_dependencies "正在安装 MongoDB 运行依赖"
install_dependencies
emit_progress 20 prepare_account "正在准备 MongoDB 运行账号"
ensure_account
work_dir="$(mktemp -d /tmp/oneinstack-mongodb.XXXXXX)"
trap 'rm -rf -- "${work_dir}"' EXIT
server_file="${work_dir}/${server_archive}"
shell_file="${work_dir}/${mongosh_archive}"
emit_progress 28 fetch_server "正在获取并校验 MongoDB 官方制品"
obtain_verified_artifact "${server_archive}" "${server_url}" "${server_signature_url}" "${server_sha256}" \
  "${server_key_url}" "${server_key_sha256}" "${server_key_fingerprint}" "${server_file}"
emit_progress 42 fetch_shell "正在获取并校验 mongosh ${mongosh_version} 制品"
obtain_project_mongosh_runtime "${shell_file}"
stage="${work_dir}/stage"; shell_stage="${work_dir}/shell"
install -d -m 0755 -- "${stage}" "${shell_stage}"
tar -xzf "${server_file}" --strip-components=1 -C "${stage}"
tar -xzf "${shell_file}" -C "${shell_stage}"
(cd -- "${shell_stage}" && sha256sum --check --strict files.sha256 >/dev/null) || die "ARTIFACT_INVALID: private mongosh inventory mismatch."
[[ -x "${stage}/bin/mongod" && -x "${shell_stage}/bin/mongosh" && -d "${shell_stage}/libexec/mongosh" ]] || die "ARTIFACT_INVALID: staged MongoDB or private mongosh is missing."
install -d -m 0755 -- "${stage}/libexec"
cp -a -- "${shell_stage}/libexec/mongosh" "${stage}/libexec/"
install -m 0755 -- "${shell_stage}/bin/mongosh" "${stage}/bin/mongosh"
install -m 0644 -- "${shell_stage}/runtime-info.json" "${stage}/libexec/mongosh/runtime-info.json"
install -m 0644 -- "${shell_stage}/NOTICE.txt" "${stage}/libexec/mongosh/NOTICE.txt"
cp -a -- "${shell_stage}/licenses" "${stage}/libexec/mongosh/"
validate_cn_runtime_linkage "${stage}/bin/mongod" "${stage}/libexec/mongosh/node"
validate_runtime_composition "${stage}" || die "ARTIFACT_VERSION_MISMATCH: private mongosh composition is invalid."
"${stage}/bin/mongod" --version | grep -Fq "db version v${software_version}" || die "ARTIFACT_VERSION_MISMATCH: mongod version is not ${software_version}."
"${stage}/bin/mongosh" --version | grep -Fqx "${mongosh_version}" || die "ARTIFACT_VERSION_MISMATCH: mongosh version is not ${mongosh_version}."
emit_progress 72 prepare_rollback "正在创建 MongoDB 事务回滚点"
prepare_rollback
emit_progress 84 install_files "正在部署 MongoDB 受管二进制"
[[ -d "$(dirname -- "${install_dir}")" ]] || install -d -m 0755 -- "$(dirname -- "${install_dir}")"
mv -- "${stage}" "${install_dir}"
chown -R root:root "${install_dir}"
# The staged archive originated in /tmp; restore the host policy's runtime labels.
if [[ -r /sys/fs/selinux/enforce ]]; then
  command -v restorecon >/dev/null 2>&1 || die "SELINUX_TOOL_MISSING: install policycoreutils to restore MongoDB runtime labels."
  restorecon -R -- "${install_dir}" || die "SELINUX_LABEL_RESTORE_FAILED: cannot restore MongoDB runtime labels."
fi
printf '%s\n' "${software_version}" >"${state_dir}/pending-version"
printf '%s\n' "${server_sha256}" >"${state_dir}/pending-source-sha256"
printf '%s\n' "${mongosh_runtime_id}" >"${state_dir}/pending-runtime-composition"
printf '%s\n' "${mongosh_sha256}" >"${state_dir}/pending-runtime-sha256"
emit_progress 100 install_completed "MongoDB ${software_version} 二进制部署完成"
