#!/usr/bin/env bash
set -Eeuo pipefail

script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
component_dir="$(cd -- "${script_dir}/.." && pwd)"
output_dir="${1:-}"
os_id="${2:-}"
os_version="${3:-}"
architecture="${4:-}"
source_dir="${5:-}"
package_dir="${6:-}"

usage() {
  printf 'Usage: %s OUTPUT OS_ID OS_VERSION ARCH SOURCE_DIR PACKAGE_DIR\n' "${BASH_SOURCE[0]}" >&2
  printf 'SOURCE_DIR must contain the verified Apache, APR, APR-util, and nghttp2 archives.\n' >&2
  printf 'PACKAGE_DIR must contain the target offline .deb or .rpm dependency set.\n' >&2
  exit 64
}

[[ -n "${output_dir}" && -n "${os_id}" && -n "${os_version}" && -n "${architecture}" && -n "${source_dir}" && -n "${package_dir}" ]] || usage
[[ "${architecture}" == amd64 || "${architecture}" == arm64 ]] || usage
case "${os_id}:${os_version}:${architecture}" in
  ubuntu:22.04:amd64|ubuntu:24.04:amd64|ubuntu:26.04:amd64|debian:12:amd64|rocky:9:amd64|centos:7:amd64|ubuntu:24.04:arm64) ;;
  *) printf 'No qualified Apache 2.4.71 offline dependency set for %s %s %s\n' "$os_id" "$os_version" "$architecture" >&2; exit 65 ;;
esac
[[ "${os_id}" =~ ^[a-z0-9][a-z0-9._-]*$ && "${os_version}" =~ ^[A-Za-z0-9._-]+$ ]] || usage
[[ "${output_dir}" == /* && "$(realpath -m -- "${output_dir}")" == "${output_dir}" ]] || usage
case "${output_dir}" in
  /|/tmp|/private/tmp|/usr|/usr/local|/var|/var/tmp|/data|/home|/root|"${component_dir}"|"${component_dir}"/*)
    printf 'refusing to overwrite a broad or component source directory: %s\n' "${output_dir}" >&2
    exit 64
    ;;
esac
case "${component_dir}" in
  "${output_dir}"|"${output_dir}"/*)
    printf 'refusing to overwrite a parent of the component source directory: %s\n' "${output_dir}" >&2
    exit 64
    ;;
esac
[[ -f "${component_dir}/manifest.yaml" ]] || { printf 'manifest.yaml is missing.\n' >&2; exit 66; }
[[ -d "${source_dir}" && -d "${package_dir}" ]] || { printf 'source or package input directory is missing.\n' >&2; exit 66; }
source_real="$(realpath -m -- "${source_dir}")"
package_real="$(realpath -m -- "${package_dir}")"
case "${source_real}" in "${output_dir}"|"${output_dir}"/*) printf 'output directory overlaps source input.\n' >&2; exit 64 ;; esac
case "${package_real}" in "${output_dir}"|"${output_dir}"/*) printf 'output directory overlaps package input.\n' >&2; exit 64 ;; esac

source_sha256() {
  case "$1" in
    httpd-2.4.71.tar.gz) printf '%s\n' 6b0433674ded858d2ac01e95345935ce127d5d287471762f0a7f10f4969cbfe8 ;;
    apr-1.7.6.tar.gz) printf '%s\n' 6a10e7f7430510600af25fabf466e1df61aaae910bf1dc5d10c44a4433ccc81d ;;
    apr-util-1.6.6.tar.gz) printf '%s\n' acd5f38440eda830e40c4fe35c2a6b8119493cfdba9c9d73d985c317beb4e4f8 ;;
    nghttp2-1.68.1.tar.gz) printf '%s\n' ceb434c1f9dfe2a9d305b6b797786fb9227484dfa88508d14ca1c50263db55d3 ;;
    *) return 1 ;;
  esac
}

offline_rpm_package_present() {
  local package_dir="$1" package_name="$2" package_file
  if command -v rpm >/dev/null 2>&1; then
    while IFS= read -r -d '' package_file; do
      if rpm -qp --qf '%{NAME}\n' "${package_file}" 2>/dev/null | grep -Fxq "${package_name}"; then
        return 0
      fi
    done < <(find "${package_dir}" -maxdepth 1 -type f -name '*.rpm' -print0 2>/dev/null)
  else
    find "${package_dir}" -maxdepth 1 -type f -name "${package_name}-*.rpm" -print -quit 2>/dev/null | grep -q .
  fi
  return 1
}

bundle_file="${output_dir}/artifacts/${architecture}"
bundle_packages="${output_dir}/packages/${os_id}/${os_version}/${architecture}"
rm -rf -- "${output_dir}"
install -d -m 0755 -- "${bundle_file}" "${bundle_packages}"
install -m 0644 -- "${component_dir}/manifest.yaml" "${output_dir}/manifest.yaml"
printf 'component=apache\npackageVersion=1.0.35\nsoftwareVersion=2.4.71\nosId=%s\nosVersion=%s\narchitecture=%s\n' \
  "${os_id}" "${os_version}" "${architecture}" >"${output_dir}/bundle-info"
chmod 0644 "${output_dir}/bundle-info"

for archive in httpd-2.4.71.tar.gz apr-1.7.6.tar.gz apr-util-1.6.6.tar.gz nghttp2-1.68.1.tar.gz; do
  input="${source_dir}/${archive}"
  [[ -f "${input}" ]] || { printf 'missing source archive: %s\n' "${archive}" >&2; exit 66; }
  printf '%s  %s\n' "$(source_sha256 "${archive}")" "${input}" | sha256sum --check --status || {
    printf 'source archive checksum mismatch: %s\n' "${archive}" >&2
    exit 65
  }
  install -m 0644 -- "${input}" "${bundle_file}/${archive}"
done

find "${package_dir}" -maxdepth 1 -type f \( -name '*.deb' -o -name '*.rpm' \) -exec install -m 0644 -- '{}' "${bundle_packages}/" \;
find "${bundle_packages}" -maxdepth 1 -type f \( -name '*.deb' -o -name '*.rpm' \) -print -quit | grep -q . || {
  printf 'no offline .deb or .rpm packages were supplied.\n' >&2
  exit 66
}
if find "${bundle_packages}" -maxdepth 1 -type f -name '*.rpm' -print -quit | grep -q . &&
  ! offline_rpm_package_present "${bundle_packages}" libnghttp2-devel; then
  printf 'missing required RPM package: libnghttp2-devel (offline Apache Bundle for %s %s)\n' \
    "${os_id}" "${os_version}" >&2
  exit 66
fi
if find "${bundle_packages}" -maxdepth 1 -type f -name '*.rpm' -print -quit | grep -q .; then
  offline_rpm_package_present "${bundle_packages}" acl || {
    printf 'missing required RPM package: acl\n' >&2
    exit 66
  }
elif ! find "${bundle_packages}" -maxdepth 1 -type f -name 'acl_*.deb' -print -quit | grep -q .; then
  printf 'missing required DEB package: acl\n' >&2
  exit 66
fi

checksum_file="${output_dir}/files.sha256"
while IFS= read -r relative; do
  (cd -- "${output_dir}" && sha256sum "${relative}")
done < <(cd -- "${output_dir}" && find . -type f ! -name files.sha256 -print | sed 's#^\./##' | sort) >"${checksum_file}"
chmod 0644 "${checksum_file}"
printf 'Offline Apache Bundle created: %s\n' "${output_dir}"
