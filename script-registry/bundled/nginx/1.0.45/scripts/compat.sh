#!/usr/bin/env bash
# Sourced only by Nginx install/precheck. Never replay shell text from nginx -V.
nginx_compat_args=()
nginx_compat_brotli=false
nginx_compat_http3=false
inspect_nginx_compatibility() {
  local output arguments option module
  [[ -x "${nginx_binary}" ]] || return 0
  output="$("${nginx_binary}" -V 2>&1)" || die "NGINX_COMPAT_PROBE_FAILED: Cannot inspect the existing binary."
  [[ "${output}" == *'nginx version: nginx/'* ]] || die "NGINX_COMPAT_UNSUPPORTED: Only upstream Nginx can be migrated."
  arguments="${output##*configure arguments: }"
  [[ "${arguments}" != "${output}" ]] || die "NGINX_COMPAT_PROBE_FAILED: Missing build metadata."
  # Whitespace/quoted custom configure values are intentionally rejected.
  for option in ${arguments}; do
    case "${option}" in
      --add-module=*)
        module="${option#*=}"; module="${module##*/}"
        [[ "${module}" == ngx_brotli ]] || die "NGINX_MODULE_UNSUPPORTED: Existing third-party modules require a matching package; no files or services were replaced."
        nginx_compat_brotli=true ;;
      --with-http_v3_module) nginx_compat_http3=true ;;
      --with-threads|--with-file-aio|--with-debug|--with-compat|--with-openssl-opt=no-tests) nginx_compat_args+=("${option}") ;;
      --with-ld-opt=-ljemalloc) nginx_compat_args+=("${option}") ;;
      --build=*|--prefix=*|--user=*|--group=*|--with-openssl=*|--with-pcre=*|--with-pcre-jit|--with-http_ssl_module|--with-http_v2_module|--with-http_stub_status_module|--with-http_sub_module|--with-http_gzip_static_module|--with-http_realip_module|--with-http_flv_module|--with-http_mp4_module|--with-stream|--with-stream_ssl_module|--with-stream_ssl_preread_module) ;;
      *) die "NGINX_MODULE_UNSUPPORTED: Existing build options are outside this package's supported compatibility profile; original installation preserved." ;;
    esac
  done
  if [[ "${nginx_compat_brotli}" == true || "${nginx_compat_http3}" == true ]]; then
    [[ "${os_id}:${os_major}:${host_architecture}" == debian:12:amd64 ]] ||
      die "NGINX_COMPAT_PLATFORM_UNVERIFIED: Brotli/HTTP3 preservation is currently validated for Debian 12 amd64 only; original service preserved."
  fi
  if [[ "${ONEINSTACK_NGINX_MIGRATION:-false}" == true ]]; then
    [[ -f "${install_dir}/conf/nginx.conf" ]] || die "NGINX_MIGRATION_INVALID: Existing configuration is missing."
    [[ ! -f "${state_dir}/version" ]] || die "NGINX_MIGRATION_INVALID: Already managed; use the normal upgrade."
    legacy_nginx_service_matches || die "NGINX_MIGRATION_INVALID: Legacy unit does not match the installation."
    legacy_nginx_is_active || die "NGINX_MIGRATION_INVALID: Legacy service is not active."
    # Package-managed /etc/nginx migration has a separate transaction.
    if { command -v dpkg-query >/dev/null && dpkg-query -W -f='${Status}' nginx 2>/dev/null | grep -Fq 'install ok installed'; } ||
       { command -v rpm >/dev/null && rpm -qa 'nginx*' 2>/dev/null | grep -q .; }; then
      die "NGINX_MIGRATION_UNSUPPORTED: Distribution package ownership must be resolved first."
    fi
    "${nginx_binary}" -t || die "NGINX_MIGRATION_INVALID: Existing configuration is invalid."
  fi
}
compat_artifact() {
  local filename="$1" url="$2" digest="$3" destination="$4"
  if [[ "${install_mode}" == offline ]]; then
    [[ -f "${offline_package_path}/artifacts/${host_architecture}/${filename}" ]] ||
      die "NGINX_OFFLINE_COMPAT_MISSING: Bundle lacks a pinned module/TLS source artifact."
    cp -- "${offline_package_path}/artifacts/${host_architecture}/${filename}" "${destination}"
  else
    curl --proto '=https' --tlsv1.2 --fail --location --retry 3 --connect-timeout 20 --max-time 300 --output "${destination}" "${url}"
  fi
  printf '%s  %s\n' "${digest}" "${destination}" | sha256sum --check --status || die "NGINX_COMPAT_CHECKSUM_FAILED: Module/TLS source checksum mismatch."
}
prepare_nginx_compatibility() {
  local work="$1" jobs
  jobs="$(getconf _NPROCESSORS_ONLN 2>/dev/null || echo 1)"
  [[ "${jobs}" =~ ^[1-9][0-9]*$ ]] || jobs=1
  if [[ "${nginx_compat_brotli}" == true || "${nginx_compat_http3}" == true ]]; then
    if [[ "${install_mode}" == offline ]]; then
      [[ "${nginx_compat_brotli}" != true ]] || require_command cmake
      [[ "${nginx_compat_http3}" != true ]] || require_command perl
    else
      local dependencies=()
      [[ "${nginx_compat_brotli}" != true ]] || dependencies+=(cmake)
      [[ "${nginx_compat_http3}" != true ]] || dependencies+=(perl)
      case "${package_manager}" in
        apt) DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends "${dependencies[@]}" ;;
        dnf|yum) "${package_manager}" install -y "${dependencies[@]}" ;;
        zypper) zypper --non-interactive install --no-recommends "${dependencies[@]}" ;;
      esac
    fi
  fi
  if [[ "${nginx_compat_brotli}" == true ]]; then
    emit_progress 42 compat.brotli "正在准备固定版本 Brotli 模块"
    compat_artifact ngx_brotli-a71f9312.tar.gz https://codeload.github.com/google/ngx_brotli/tar.gz/a71f9312c2deb28875acc7bacfdd5695a111aa53 1d21be34f3b7b6d05a8142945e59b3a47665edcdfe0f3ee3d3dbef121f90c08c "${work}/ngx_brotli.tar.gz"
    compat_artifact brotli-1.2.1.tar.gz https://codeload.github.com/google/brotli/tar.gz/v1.2.1 98d35d11a78dc453aebb7d10c3748f3f73ff78c8267c0dc697b8631f67bf7e8f "${work}/brotli.tar.gz"
    mkdir "${work}/ngx_brotli"
    tar -xzf "${work}/ngx_brotli.tar.gz" --strip-components=1 -C "${work}/ngx_brotli"
    tar -xzf "${work}/brotli.tar.gz" --strip-components=1 -C "${work}/ngx_brotli/deps/brotli"
    (cd "${work}/ngx_brotli/deps/brotli" && mkdir out && cd out &&
      cmake -DCMAKE_BUILD_TYPE=Release -DBUILD_SHARED_LIBS=OFF -DBROTLI_DISABLE_TESTS=ON .. && cmake --build . -- -j"${jobs}")
    nginx_compat_args+=("--add-module=${work}/ngx_brotli")
  fi
  if [[ "${nginx_compat_http3}" == true ]]; then
    emit_progress 45 compat.http3 "正在准备保留 HTTP/3 所需的 TLS 源码"
    compat_artifact openssl-3.5.10.tar.gz https://www.openssl.org/source/openssl-3.5.10.tar.gz 809c73022dfbda5dc7c6c6908cb838d59cbbace61c02f4e6b5cbf0b3c456ca03 "${work}/openssl.tar.gz"
    mkdir "${work}/openssl"
    tar -xzf "${work}/openssl.tar.gz" --strip-components=1 -C "${work}/openssl"
    nginx_compat_args+=(--with-http_v3_module "--with-openssl=${work}/openssl" --with-openssl-opt=no-tests)
  fi
}
