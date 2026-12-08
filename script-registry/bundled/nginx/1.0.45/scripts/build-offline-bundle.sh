#!/usr/bin/env bash
# shellcheck disable=SC2034,SC2154
set -Eeuo pipefail
script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
component_dir="$(dirname -- "${script_dir}")"
output="${1:-}"; selected_version="${2:-}"; packages="${3:-}"; artifacts="${4:-}"
[[ "$#" == 4 && -n "${output}" && -n "${selected_version}" && -d "${packages}" && -d "${artifacts}" ]] || {
  printf 'Usage: %s OUTPUT SOFTWARE_VERSION NATIVE_PACKAGE_DIR OFFICIAL_SOURCE_DIR\n' "$0" >&2; exit 64;
}
[[ "${output}" == /* && "$(realpath -m -- "${output}")" == "${output}" ]] || exit 64
case "${output}" in /|/tmp|/var/tmp|/usr|/usr/local|/var|/data|/home|/root) exit 64;; esac
packages="$(realpath -m -- "${packages}")"; artifacts="$(realpath -m -- "${artifacts}")"
for input in "${component_dir}" "${packages}" "${artifacts}"; do
  [[ "${output}" != "${input}" && "${output}" != "${input}"/* && "${input}" != "${output}"/* ]] || exit 64
done
[[ ! -e "${output}" && ! -L "${output}" && ! -e "${output}.tar.gz" && ! -L "${output}.tar.gz" ]] || {
  printf 'Refusing to overwrite an existing Bundle or archive.\n' >&2; exit 73;
}
# common.sh recognizes only this actual builder entry, not an environment
# variable. No installation parameters, action lock or live state are loaded.
# shellcheck source=common.sh
source "${script_dir}/common.sh"
require_root
software_version="${selected_version}"; install_mode=center; offline_package_path=''
validate_inputs; check_host; nginx_offline_profile
nginx_security_protected_ancestors "${output}"
require_command gpg; require_command tar
parent="$(dirname -- "${output}")"; [[ -d "${parent}" ]] || install -d -m 0700 "${parent}"
work="$(mktemp -d "${parent}/.nginx-bundle.XXXXXXXX")"
trap 'rm -rf -- "${work}"' EXIT
stage="${work}/bundle"
install -d -m 0755 "${stage}" "${stage}/scripts" "${stage}/files" "${stage}/artifacts/${host_architecture}" "${stage}/keys/nginx"
install -m 0644 "${component_dir}/manifest.yaml" "${stage}/manifest.yaml"
cp -a --no-preserve=ownership -- "${component_dir}/scripts/." "${stage}/scripts/"
cp -a --no-preserve=ownership -- "${component_dir}/files/." "${stage}/files/"
package_target="${stage}/packages/${os_id}/${os_version}/${host_architecture}"
install -d -m 0755 "${package_target}"
extension=rpm; [[ "${package_manager}" != apt ]] || extension=deb
package_index=0
shopt -s dotglob
for package in "${packages}/"*; do
  [[ -f "${package}" && ! -L "${package}" && "${package}" == *."${extension}" ]] || die 'NGINX_OFFLINE_PACKAGE_INPUT_INVALID: provide a flat authenticated native package closure.'
  if [[ "${package_manager}" == apt ]]; then
    package_index=$((package_index + 1))
    install -m 0644 "${package}" "${package_target}/${package_index}.deb"
  else
    install -m 0644 "${package}" "${package_target}/"
  fi
done
shopt -u dotglob
nginx_offline_cli lock "${package_target}" --output "${stage}/repository-lock.json"
for suffix in '' .asc; do
  [[ -f "${artifacts}/${source_archive}${suffix}" && ! -L "${artifacts}/${source_archive}${suffix}" ]] || die 'NGINX_OFFLINE_SOURCE_MISSING: fixed official source and signature required.'
  install -m 0644 "${artifacts}/${source_archive}${suffix}" "${stage}/artifacts/${host_architecture}/"
done
for index in "${!nginx_release_signing_key_urls[@]}"; do
  name="${nginx_release_signing_key_urls[${index}]##*/}"
  [[ -f "${artifacts}/${name}" && ! -L "${artifacts}/${name}" ]] || die 'NGINX_OFFLINE_SOURCE_KEY_MISSING: official source key input required.'
  install -m 0644 "${artifacts}/${name}" "${stage}/keys/nginx/release-${index}.key"
done
install_mode=offline; offline_package_path="${stage}"
download_verified "${work}/${source_archive}"
# The signature verifier's private temporary keyring stays outside the Bundle.
printf '{"schemaVersion":1,"component":"nginx","packageVersion":"%s","softwareVersion":"%s","osId":"%s","osVersion":"%s","architecture":"%s","packageManager":"%s"}\n' \
 "${package_version}" "${software_version}" "${os_id}" "${os_version}" "${host_architecture}" "${package_manager}" > "${stage}/bundle-info"
while IFS= read -r -d '' path; do
  (cd "${stage}"; sha256sum "${path#"${stage}/"}")
done < <(find "${stage}" -type f ! -name files.sha256 -print0 | LC_ALL=C sort -z) > "${stage}/files.sha256"
nginx_offline_transaction plan
mv -T -- "${stage}" "${output}"
archive="${work}/bundle.tar.gz"
tar -C "${output}" --sort=name -czf "${archive}" manifest.yaml scripts files artifacts keys packages bundle-info repository-lock.json files.sha256
max_bytes="${ONEINSTACK_OFFLINE_BUNDLE_MAX_BYTES:-134217728}"
[[ "${max_bytes}" =~ ^[0-9]+$ && "${max_bytes}" -ge 1048576 ]] || exit 64
(( $(stat -c '%s' "${archive}") <= max_bytes )) || die 'NGINX_OFFLINE_BUNDLE_TOO_LARGE: typed Bundle exceeds the Panel import limit; output retained for review.'
mv -T -- "${archive}" "${output}.tar.gz"
printf 'Nginx signed native offline Bundle created: %s.tar.gz\n' "${output}"
