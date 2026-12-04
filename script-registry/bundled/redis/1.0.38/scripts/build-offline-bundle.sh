#!/usr/bin/env bash
set -Eeuo pipefail
umask 027
script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)"
component_dir="$(cd -- "${script_dir}/.." && pwd -P)"
output="${1:-}";os_id="${2:-}";os_version="${3:-}";architecture="${4:-}";source_dir="${5:-}";package_dir="${6:-}"
[[ $# == 6 && -n "${output}" && -n "${source_dir}" && -n "${package_dir}" ]] || {
  printf 'Usage: %s OUTPUT OS_ID OS_VERSION ARCH SOURCE_DIR PACKAGE_DIR\n' "$0" >&2;exit 64
}
case "${os_id}:${os_version}:${architecture}" in
  ubuntu:22.04:amd64|ubuntu:24.04:amd64|ubuntu:26.04:amd64|debian:12:amd64|rocky:9*:amd64|ubuntu:24.04:arm64|centos:7*:amd64) ;;
  *) printf 'UNSUPPORTED_PLATFORM: no qualified Redis offline bundle for %s %s %s\n' "${os_id}" "${os_version}" "${architecture}" >&2;exit 65 ;;
esac
[[ "${output}" == /* && "$(realpath -m -- "${output}")" == "${output}" && ! -e "${output}" && ! -L "${output}" ]] || {
  printf 'OUTPUT must be a new normalized absolute path.\n' >&2;exit 64
}
source_dir="$(realpath -e -- "${source_dir}")";package_dir="$(realpath -e -- "${package_dir}")"
for input in "${source_dir}" "${package_dir}" "${component_dir}";do
  case "${input}" in "${output}"|"${output}"/*) printf 'OUTPUT overlaps input.\n' >&2;exit 64 ;; esac
  case "${output}" in "${input}"|"${input}"/*) printf 'OUTPUT overlaps input.\n' >&2;exit 64 ;; esac
done
versions=(7.4.12 8.12.0)
[[ "${os_id}:${os_version}" != centos:7* ]] || versions=(7.4.12)
source_digest() {
  case "$1" in
    7.4.12) printf '%s\n' 56588ee1648539556f2b6cf4e873e3734afbbe40fa952fec2fcd6b6d7dae2924 ;;
    8.12.0) printf '%s\n' b0100a879b2d45dc97d8fda941127609d648f8913008db1b65a2f72a8ae36c8b ;;
    *) return 1 ;;
  esac
}
for version in "${versions[@]}";do
  printf '%s  %s\n' "$(source_digest "${version}")" "${source_dir}/redis-${version}.tar.gz" | sha256sum --check --status || {
    printf 'Official Redis source checksum mismatch: %s\n' "${version}" >&2;exit 65
  }
done
shopt -s nullglob
case "${os_id}" in
  ubuntu|debian) packages=("${package_dir}/"*.deb);format=deb;required=(acl build-essential ca-certificates gzip libssl-dev tar xz-utils) ;;
  rocky|centos) packages=("${package_dir}/"*.rpm);format=rpm;required=(acl ca-certificates gcc gcc-c++ gzip make openssl-devel tar xz) ;;
esac
((${#packages[@]} > 0)) || { printf 'Offline Redis build dependency set is empty.\n' >&2;exit 66; }
names=();native_deb=amd64;native_rpm=x86_64
[[ "${architecture}" != arm64 ]] || { native_deb=arm64;native_rpm=aarch64; }
for package in "${packages[@]}";do
  if [[ "${format}" == deb ]];then
    name="$(dpkg-deb -f "${package}" Package)";arch="$(dpkg-deb -f "${package}" Architecture)"
    [[ "${arch}" == "${native_deb}" || "${arch}" == all ]] || { printf 'Foreign DEB architecture: %s\n' "${arch}" >&2;exit 65; }
  else
    name="$(rpm -qp --qf '%{NAME}' "${package}")";arch="$(rpm -qp --qf '%{ARCH}' "${package}")"
    [[ "${arch}" == "${native_rpm}" || "${arch}" == noarch ]] || { printf 'Foreign RPM architecture: %s\n' "${arch}" >&2;exit 65; }
  fi
  names+=("${name}")
done
for name in "${required[@]}";do
  printf '%s\n' "${names[@]}" | grep -Fxq -- "${name}" || { printf 'Missing Redis build dependency: %s\n' "${name}" >&2;exit 66; }
done
printf '%s\n' "${names[@]}" | grep -Eq '^(pkg-config|pkgconf|pkgconf-bin|pkgconfig|pkgconf-pkg-config)$' || {
  printf 'Missing pkg-config provider.\n' >&2;exit 66
}
repository_builder=""
if [[ "${format}" == rpm ]]; then
  for command_name in createrepo_c createrepo; do
    if command -v "${command_name}" >/dev/null 2>&1; then repository_builder="${command_name}"; break; fi
  done
  [[ -n "${repository_builder}" ]] || { printf 'RPM bundles require createrepo_c or createrepo on the build host.\n' >&2;exit 66; }
fi
install -d -m 0755 -- "$(dirname -- "${output}")"
staging="$(mktemp -d "$(dirname -- "${output}")/.redis-offline.XXXXXX")"
trap 'rm -rf -- "${staging}"' EXIT
install -d -m 0755 -- "${staging}/artifacts/${architecture}" "${staging}/packages/${os_id}/${os_version}/${architecture}"
install -m 0644 -- "${component_dir}/manifest.yaml" "${staging}/manifest.yaml"
cp -a -- "${component_dir}/scripts" "${staging}/scripts"
for version in "${versions[@]}";do
  install -m 0644 -- "${source_dir}/redis-${version}.tar.gz" "${staging}/artifacts/${architecture}/"
done
install -m 0644 -- "${packages[@]}" "${staging}/packages/${os_id}/${os_version}/${architecture}/"
if [[ "${format}" == rpm ]]; then
  "${repository_builder}" "${staging}/packages/${os_id}/${os_version}/${architecture}"
  [[ -f "${staging}/packages/${os_id}/${os_version}/${architecture}/repodata/repomd.xml" ]] || { printf 'RPM repository generation failed.\n' >&2;exit 66; }
fi
printf 'component=redis\npackageVersion=1.0.38\nosId=%s\nosVersion=%s\narchitecture=%s\nsoftwareVersions=%s\n' \
  "${os_id}" "${os_version}" "${architecture}" "${versions[*]}" >"${staging}/bundle-info"
(
  cd -- "${staging}"
  # The output checksum file is excluded from the input stream.
  # shellcheck disable=SC2094
  find . -type f ! -name files.sha256 -print0 | sort -z | xargs -0 sha256sum >files.sha256
  sha256sum --check --strict files.sha256 >/dev/null
)
mv -- "${staging}" "${output}";trap - EXIT
printf 'Redis offline bundle: %s\n' "${output}"
