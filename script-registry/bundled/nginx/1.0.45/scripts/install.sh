#!/usr/bin/env bash
set -Eeuo pipefail
source "$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/common.sh"
source "$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/compat.sh"
require_root; validate_inputs; check_host
nginx_security_preflight
inspect_nginx_compatibility
if [[ "${install_mode}" == "offline" ]]; then validate_offline_bundle; fi
emit_progress 5 install_dependencies "正在安装 Nginx 编译依赖"
install_dependencies
require_command getfacl; require_command setfacl; require_command perl
preflight_runtime_paths
emit_progress 15 prepare_account "正在准备 Nginx 运行账户"
ensure_account
install -d -m 0755 -- /usr/local/src
work_dir="$(mktemp -d /usr/local/src/oneinstack-nginx.XXXXXX)"
nginx_security_trap
archive="${work_dir}/${source_archive}"
emit_progress 22 download "正在下载 Nginx 源码"
download_verified "${archive}"
emit_progress 35 verify_checksum "Nginx 源码校验完成"
emit_progress 40 extract "正在解压 Nginx 源码"
tar -xzf "${archive}" -C "${work_dir}"
source_dir="${work_dir}/nginx-${software_version}"; [[ -d "${source_dir}" ]] || die "Unexpected Nginx archive layout."
prepare_nginx_compatibility "${work_dir}"
cd "${source_dir}"
emit_progress 48 prepare_build "正在生成 Nginx 编译配置"
./configure --prefix="${install_dir}" --user="${run_user}" --group="${run_group}" \
  --with-http_ssl_module --with-http_v2_module --build="oneinstack-nginx-${package_version}-upstream-${software_version}" \
  --with-http_stub_status_module --with-http_sub_module --with-http_gzip_static_module \
  --with-http_realip_module --with-http_flv_module --with-http_mp4_module \
  --with-stream --with-stream_ssl_module --with-stream_ssl_preread_module --with-pcre-jit ${nginx_compat_args[@]+"${nginx_compat_args[@]}"}
emit_progress 60 compile "正在编译 Nginx"
build_jobs="$(getconf _NPROCESSORS_ONLN 2>/dev/null || echo 1)"
[[ "${build_jobs}" =~ ^[1-9][0-9]*$ ]] || build_jobs=1
# Record an interrupted build before the EXIT trap removes its workspace.
trap 'printf "\nERROR_CODE=NGINX_BUILD_INTERRUPTED\nERROR: Nginx source compilation received SIGTERM before installation cutover.\n" >&2; exit 143' TERM
make -j"${build_jobs}"
trap 'exit 143' TERM
emit_progress 82 install_files "正在暂存 Nginx 安装文件"
stage="${work_dir}/stage"; make install DESTDIR="${stage}"
[[ -x "${stage}${install_dir}/sbin/nginx" ]] || die "Staged Nginx binary is missing."
# configure.sh preserves the existing main configuration. Validate it with the
# candidate binary before prepare_rollback stops or moves the current installation.
# In particular, upstream Nginx does not include third-party modules such as Brotli.
if [[ -f "${install_dir}/conf/nginx.conf" ]]; then
  emit_progress 86 validate_preserved_config "正在使用候选 Nginx 校验现有配置"
  if ! "${stage}${install_dir}/sbin/nginx" -t -p "${install_dir}/" -c "${install_dir}/conf/nginx.conf"; then
    die "NGINX_CONFIG_INCOMPATIBLE: The candidate binary cannot load the existing configuration. Review the native diagnostic above and use a package with the required modules or explicitly migrate the configuration before retrying. Existing installation and service have not been replaced or stopped."
  fi
fi
preserve_prefix="${install_dir}"
if [[ -n "${nginx_removed_source:-}" ]]; then preserve_prefix="${nginx_removed_source}/install"; fi
if [[ -d "${preserve_prefix}" ]]; then
  emit_progress 88 stage_preserved_config "正在暂存完整的 Nginx 配置、证书和目录内数据"
  # Retain prefix-local websites, TLS directories and other payloads too. Only
  # the selected nginx executable comes from the new verified source build.
  # Never follow a retained symlink while copying or removing a staged entry.
  shopt -s dotglob nullglob
  for preserved_path in "${preserve_prefix}/"*; do
    preserved_name="${preserved_path##*/}"
    [[ "${preserved_name}" != sbin ]] || continue
    rm -rf -- "${stage}${install_dir:?}/${preserved_name}"
    cp -a -- "${preserved_path}" "${stage}${install_dir}/${preserved_name}"
  done
  for preserved_path in "${preserve_prefix}/sbin/"*; do
    [[ "${preserved_path##*/}" != nginx ]] || continue
    cp -a -- "${preserved_path}" "${stage}${install_dir}/sbin/"
  done
  shopt -u dotglob nullglob
fi
emit_progress 90 prepare_rollback "正在创建 Nginx 回滚点"
nginx_security_cutover_filesystems "${stage}${install_dir}"
prepare_rollback
if [[ -n "${nginx_removed_source:-}" ]]; then printf '%s\n' "${nginx_removed_reference}" >"${rollback_dir}/removed-source"; fi
[[ -d "$(dirname -- "${install_dir}")" ]] || install -d -m 0755 -- "$(dirname -- "${install_dir}")"
nginx_security_atomic_move "${stage}${install_dir}" "${install_dir}"
printf '%s\n' "${software_version}" >"${state_dir}/pending-version"
: >"${rollback_dir}/install-finished"
nginx_security_after
emit_progress 100 install_completed "Nginx 安装文件部署完成"
echo "Nginx ${software_version} binaries installed."
