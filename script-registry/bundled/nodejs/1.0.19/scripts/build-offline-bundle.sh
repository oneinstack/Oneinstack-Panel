#!/usr/bin/env bash
set -Eeuo pipefail
umask 027

script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)"
component_dir="$(cd -- "${script_dir}/.." && pwd -P)"
output_dir="${1:-}"
os_id="${2:-}"
os_version="${3:-}"
architecture="${4:-}"
source_dir="${5:-}"
package_dir="${6:-}"
[[ $# == 6 && -n "${output_dir}" && -n "${source_dir}" && -n "${package_dir}" ]] || {
  printf 'Usage: %s OUTPUT OS_ID OS_VERSION ARCH SOURCE_DIR PACKAGE_DIR\n' "$0" >&2
  exit 64
}
case "${os_id}:${os_version}:${architecture}" in
  ubuntu:22.04:amd64|ubuntu:24.04:amd64|ubuntu:26.04:amd64|debian:12:amd64|rocky:9*:amd64|ubuntu:24.04:arm64) ;;
  *) printf 'UNSUPPORTED_PLATFORM: no qualified Node.js offline bundle for %s %s %s\n' "${os_id}" "${os_version}" "${architecture}" >&2; exit 65 ;;
esac
[[ "${output_dir}" == /* && "$(realpath -m -- "${output_dir}")" == "${output_dir}" && ! -e "${output_dir}" && ! -L "${output_dir}" ]] || {
  printf 'OUTPUT must be a new normalized absolute path.\n' >&2; exit 64
}
source_dir="$(realpath -e -- "${source_dir}")"
package_dir="$(realpath -e -- "${package_dir}")"
for input_dir in "${source_dir}" "${package_dir}" "${component_dir}"; do
  case "${input_dir}" in "${output_dir}"|"${output_dir}"/*) printf 'OUTPUT overlaps an input directory.\n' >&2; exit 64 ;; esac
  case "${output_dir}" in "${input_dir}"|"${input_dir}"/*) printf 'OUTPUT overlaps an input directory.\n' >&2; exit 64 ;; esac
done
case "${architecture}" in
  amd64) archive=node-v22.23.5-linux-x64.tar.xz; digest=cdeb8670a0c81f51b4dc4ac61919f9b1ad917b304bf8221eb939570663d240f8; deb_arch=amd64; rpm_arch=x86_64 ;;
  arm64) archive=node-v22.23.5-linux-arm64.tar.xz; digest=2babb9eb5264860d540849f4b064a6fbdebcdc323657d9d382ce23d313fd5e09; deb_arch=arm64; rpm_arch=aarch64 ;;
esac
printf '%s  %s\n' "${digest}" "${source_dir}/${archive}" | sha256sum --check --status || {
  printf 'Official Node.js archive checksum mismatch.\n' >&2; exit 65
}
shopt -s nullglob
case "${os_id}" in
  ubuntu|debian) packages=("${package_dir}/"*.deb); required=(ca-certificates tar xz-utils libstdc++6 libgcc-s1); format=deb ;;
  rocky) packages=("${package_dir}/"*.rpm); required=(ca-certificates tar xz libstdc++ libgcc); format=rpm ;;
esac
((${#packages[@]} > 0)) || { printf 'Offline runtime dependency set is empty.\n' >&2; exit 66; }
names=()
for package in "${packages[@]}"; do
  if [[ "${format}" == deb ]]; then
    name="$(dpkg-deb -f "${package}" Package)"
    package_arch="$(dpkg-deb -f "${package}" Architecture)"
    [[ "${package_arch}" == "${deb_arch}" || "${package_arch}" == all ]] || { printf 'Foreign offline .deb architecture.\n' >&2; exit 65; }
  else
    name="$(rpm -qp --qf '%{NAME}' "${package}")"
    package_arch="$(rpm -qp --qf '%{ARCH}' "${package}")"
    [[ "${package_arch}" == "${rpm_arch}" || "${package_arch}" == noarch ]] || { printf 'Foreign offline RPM architecture.\n' >&2; exit 65; }
  fi
  names+=("${name}")
done
for name in "${required[@]}"; do
  printf '%s\n' "${names[@]}" | grep -Fxq -- "${name}" || { printf 'Missing runtime dependency: %s\n' "${name}" >&2; exit 66; }
done
install -d -m 0755 -- "$(dirname -- "${output_dir}")"
staging="$(mktemp -d "$(dirname -- "${output_dir}")/.nodejs-offline.XXXXXX")"
trap 'rm -rf -- "${staging}"' EXIT
install -d -m 0755 -- "${staging}/artifacts/${architecture}" "${staging}/packages/${os_id}/${os_version}/${architecture}"
install -m 0644 -- "${component_dir}/manifest.yaml" "${staging}/manifest.yaml"
cp -a -- "${component_dir}/scripts" "${staging}/scripts"
install -m 0644 -- "${source_dir}/${archive}" "${staging}/artifacts/${architecture}/${archive}"
install -m 0644 -- "${packages[@]}" "${staging}/packages/${os_id}/${os_version}/${architecture}/"
printf 'component=nodejs\npackageVersion=1.0.19\nsoftwareVersion=22.23.5\nosId=%s\nosVersion=%s\narchitecture=%s\n' \
  "${os_id}" "${os_version}" "${architecture}" >"${staging}/bundle-info"
(
  cd -- "${staging}"
  # files.sha256 is explicitly excluded from the input.
  # shellcheck disable=SC2094
  find . -type f ! -name files.sha256 -print0 | sort -z | xargs -0 sha256sum >files.sha256
  sha256sum --check --strict files.sha256 >/dev/null
)
mv -- "${staging}" "${output_dir}"
trap - EXIT
printf 'Node.js offline bundle: %s\n' "${output_dir}"
