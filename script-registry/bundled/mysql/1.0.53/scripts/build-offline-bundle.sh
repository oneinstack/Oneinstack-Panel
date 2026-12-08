#!/usr/bin/env bash
# shellcheck disable=SC2034,SC2154
set -Eeuo pipefail
script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
component_dir="$(dirname -- "${script_dir}")"
output="${1:-}"; selected_version="${2:-}"; packages="${3:-}"; artifacts="${4:-}"
[[ "$#" == 4 && -n "${output}" && -n "${selected_version}" && -d "${packages}" && -d "${artifacts}" ]] || {
  printf 'Usage: %s OUTPUT SOFTWARE_VERSION NATIVE_DEB_DIR SIGNED_VENDOR_DIR\n' "$0" >&2; exit 64;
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
# Only this actual entry skips loading installation-specific persisted inputs.
source "${script_dir}/common.sh"
require_root
software_version="${selected_version}"; install_mode=center; offline_package_path=''
validate_inputs; check_host; mysql_offline_profile; mysql_tls_require_profile
mysql_guard_control_path "${output}"
max_bytes="${ONEINSTACK_OFFLINE_BUNDLE_MAX_BYTES:-134217728}"
[[ "${max_bytes}" =~ ^[0-9]+$ && "${max_bytes}" -ge 1048576 && "${max_bytes}" -le 1073741824 ]] || exit 64
for suffix in '' .asc; do
  [[ -f "${artifacts}/${source_archive}${suffix}" && ! -L "${artifacts}/${source_archive}${suffix}" ]] || die "MYSQL_OFFLINE_SOURCE_MISSING: The exact vendor archive and detached publisher signature are required."
done
(( $(stat -c '%s' "${artifacts}/${source_archive}") < max_bytes )) ||
  die "MYSQL_OFFLINE_BUNDLE_LIMIT: The full official runtime exceeds the configured Bundle limit. Use explicit matching Panel package and expanded limits; no global limit was changed."
parent="$(dirname -- "${output}")"; [[ -d "${parent}" ]] || install -d -m 0700 -- "${parent}"
work="$(mktemp -d "${parent}/.mysql-bundle.XXXXXXXX")"
trap 'rm -rf --one-file-system -- "${work}"' EXIT
stage="${work}/bundle"
install -d -m 0755 -- "${stage}" "${stage}/scripts" "${stage}/files" "${stage}/artifacts/${host_arch}"
install -m 0644 -- "${component_dir}/manifest.yaml" "${stage}/manifest.yaml"
cp -a --no-preserve=ownership -- "${component_dir}/scripts/." "${stage}/scripts/"
cp -a --no-preserve=ownership -- "${component_dir}/files/." "${stage}/files/"
package_target="${stage}/packages/${system_id}/${system_version}/${host_arch}"
install -d -m 0755 -- "${package_target}"
package_index=0
shopt -s dotglob
for package in "${packages}/"*; do
  [[ -f "${package}" && ! -L "${package}" && "${package}" == *.deb ]] || die "MYSQL_OFFLINE_PACKAGE_INPUT_INVALID: Provide a flat authenticated native DEB closure."
  package_index=$((package_index + 1))
  install -m 0644 -- "${package}" "${package_target}/${package_index}.deb"
done
shopt -u dotglob
mysql_offline_cli lock "${package_target}" --output "${stage}/repository-lock.json"
for suffix in '' .asc; do install -m 0644 -- "${artifacts}/${source_archive}${suffix}" "${stage}/artifacts/${host_arch}/"; done
vendor="${stage}/artifacts/${host_arch}/${source_archive}"
verify_source_checksum "${vendor}" || die "MYSQL_OFFLINE_SOURCE_INVALID: The vendor archive checksum does not match."
verify_source_signature "${vendor}" "${vendor}.asc"
printf '{"schemaVersion":1,"component":"mysql","packageVersion":"%s","softwareVersion":"%s","osId":"%s","osVersion":"%s","architecture":"%s","packageManager":"%s"}\n' \
 "${package_version:-1.0.53}" "${software_version}" "${system_id}" "${system_version}" "${host_arch}" "${package_manager}" >"${stage}/bundle-info"
while IFS= read -r -d '' path; do (cd "${stage}"; sha256sum "${path#"${stage}/"}"); done \
  < <(find "${stage}" -type f ! -name files.sha256 -print0 | LC_ALL=C sort -z) >"${stage}/files.sha256"
mysql_offline_cli plan "${stage}" --software "${software_version}" --package-version "${package_version:-1.0.53}"
archive="${work}/bundle.tar.gz"
tar -C "${stage}" --sort=name -czf "${archive}" manifest.yaml scripts files artifacts packages bundle-info repository-lock.json files.sha256
(( $(stat -c '%s' "${archive}") <= max_bytes )) || die "MYSQL_OFFLINE_BUNDLE_LIMIT: The complete archive exceeds the explicitly configured Panel package limit."
mv -T -- "${stage}" "${output}"
mv -T -- "${archive}" "${output}.tar.gz"
printf 'MySQL native offline Bundle created. Configure Panel package and expanded limits for this exact large Bundle before import; existing defaults were preserved.\n'
