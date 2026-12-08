#!/usr/bin/env bash
# shellcheck disable=SC2154
nginx_offline_profile() {
  [[ "${os_id}:${os_version}:${host_architecture}:${package_manager}" == rocky:9.9:amd64:dnf ||
     "${os_id}:${os_version}:${host_architecture}:${package_manager}" == ubuntu:24.04:arm64:apt ]] ||
    die 'NGINX_OFFLINE_PROFILE_UNQUALIFIED: no verified signed native offline transaction for this exact host; use a matching qualified Bundle.'
}
nginx_offline_cli() {
  local interpreter=/usr/libexec/platform-python helper
  [[ -x "${interpreter}" ]] || interpreter=/usr/bin/python3
  [[ -x "${interpreter}" ]] || die 'NGINX_OFFLINE_BOOTSTRAP_MISSING: native Python/RPM/DNF tools are required.'
  helper="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/offline.py"
  if [[ "${package_manager}" == apt ]]; then helper="${helper%offline.py}offline_apt.py"; interpreter=/usr/bin/python3; fi
  env -u PYTHONPATH -u PYTHONHOME PYTHONNOUSERSITE=1 "${interpreter}" -I "${helper}" "$@"
}
nginx_offline_validate() {
  nginx_offline_profile
  nginx_security_protected_ancestors "${offline_package_path}"
  nginx_offline_cli validate "${offline_package_path}" --software "${software_version}" --package-version "${package_version}"
  local index
  [[ -f "${offline_package_path}/artifacts/${host_architecture}/${source_archive}" &&
     -f "${offline_package_path}/artifacts/${host_architecture}/${source_archive}.asc" ]] ||
    die 'NGINX_OFFLINE_SOURCE_MISSING: the fixed source archive and publisher signature are required.'
  for index in "${!nginx_release_signing_key_urls[@]}"; do
    [[ -f "${offline_package_path}/keys/nginx/release-${index}.key" ]] || die 'NGINX_OFFLINE_SOURCE_KEY_MISSING: the pinned source publisher keys are required.'
  done
}
nginx_offline_transaction() {
  nginx_offline_validate
  nginx_offline_cli "$1" "${offline_package_path}" --software "${software_version}" --package-version "${package_version}"
}
