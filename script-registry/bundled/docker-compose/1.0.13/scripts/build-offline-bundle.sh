#!/usr/bin/env bash
set -Eeuo pipefail
script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)"
component_dir="$(cd -- "${script_dir}/.." && pwd)"
# Build on the real target OS/architecture, from operator-qualified native
# dependency downloads. This never substitutes another distribution's packages.
output="${1:-}"; target_os="${2:-}"; target_version="${3:-}"; target_arch="${4:-}"; artifacts="${5:-}"; packages="${6:-}"
[[ "$#" == 6 && "${output}" == /* && -d "${artifacts}" && -d "${packages}" ]] || { printf 'Usage: %s OUTPUT OS_ID OS_VERSION ARCH SDK_DIR NATIVE_PACKAGE_DIR\n' "$0" >&2; exit 64; }
source "${script_dir}/common.sh"
check_host
[[ "${target_os}" == "${system_id}" && "${target_version}" == "${system_version}" && "${target_arch}" == "${host_arch}" ]] || die "OFFLINE_BUILDER_HOST_MISMATCH: run this builder on the actual target system/version/architecture."
[[ "${package_manager}" != zypper ]] || die "OFFLINE_DEPENDENCY_UNQUALIFIED: native SUSE repository/signature validation must be qualified before offline publication."
mkdir -p "$(dirname "${output}")"
output="$(realpath -m "${output}")"
artifacts="$(realpath -e "${artifacts}")"; packages="$(realpath -e "${packages}")"
case "${output}" in /|/tmp|/var|/var/tmp|/usr|/usr/local|/data|/home|/root|"${component_dir}"|"${component_dir}"/*|"${artifacts}"|"${artifacts}"/*|"${packages}"|"${packages}"/*) die "Refusing broad/source/input output path.";; esac
[[ ! -e "${output}" && ! -L "${output}" ]] || die "Refusing to overwrite an existing offline Bundle."
input="${artifacts}/${artifact_name}"
[[ -f "${input}" && ! -L "${input}" && "$(artifact_checksum "${input}")" == "${artifact_sha256}" ]] || die "COMPOSE_ARTIFACT_CHECKSUM_MISMATCH: provide the fixed r5 security SDK."
local_packages=(); mapfile -t local_packages < <(find "${packages}" -maxdepth 1 -type f \( -name '*.deb' -o -name '*.rpm' \) -print | sort)
((${#local_packages[@]} > 0)) || die "Native dependency closure is missing."
identities="$(mktemp)"; trap 'rm -f -- "${identities}"' EXIT
for package in "${local_packages[@]}"; do
  case "$(basename "${package}")" in *[!A-Za-z0-9._+:%~-]*) die "Native dependency filename is unsafe.";; esac
  if [[ "${package_manager}" == apt ]]; then
    [[ "${package}" == *.deb ]] || die "Foreign package format."
    arch="$(dpkg-deb -f "${package}" Architecture)"; name="$(dpkg-deb -f "${package}" Package)"; version="$(dpkg-deb -f "${package}" Version)"
    [[ "${arch}" == "${host_arch}" || "${arch}" == all ]] || die "Foreign DEB architecture."
  else
    [[ "${package}" == *.rpm ]] || die "Foreign package format."
    expected=x86_64; [[ "${host_arch}" != arm64 ]] || expected=aarch64
    arch="$(rpm -qp --qf '%{ARCH}' "${package}")"; name="$(rpm -qp --qf '%{NAME}' "${package}")"; version="$(rpm -qp --qf '%{EPOCHNUM}:%{VERSION}-%{RELEASE}' "${package}")"
    [[ "${arch}" == "${expected}" || "${arch}" == noarch ]] || die "Foreign RPM architecture."
    signatures="$(rpm --checksig "${package}")" || die "Native RPM signature verification failed."
    [[ "${signatures}" != *NOKEY* && "${signatures}" != *'NOT OK'* && "${signatures}" == *signatures* ]] || die "Native RPM trusted signing key/signature is missing."
  fi
  printf '%s %s %s %s %s\n' "${name}" "${version}" "${arch}" "$(artifact_checksum "${package}")" "$(basename "${package}")" >>"${identities}"
done
[[ -z "$(awk '{print $1}' "${identities}" | sort | uniq -d)" ]] || die "Dependency closure contains duplicate native package names/versions."
while IFS= read -r name; do grep -Eq "^${name} " "${identities}" || die "OFFLINE_DEPENDENCY_MISSING: native closure must include ${name}."; done < <(compose_dependency_roots)
install -d -m 0755 "${output}/scripts" "${output}/artifacts/${host_arch}" "${output}/packages/${system_id}/${system_version}/${host_arch}"
install -m 0644 "${component_dir}/manifest.yaml" "${component_dir}/runtime-binaries.sha256" "${output}/"
find "${component_dir}/scripts" -maxdepth 1 -type f -name '*.sh' -exec install -m 0755 '{}' "${output}/scripts/" \;
install -m 0644 "${input}" "${output}/artifacts/${host_arch}/${artifact_name}"
package_root="${output}/packages/${system_id}/${system_version}/${host_arch}"
for package in "${local_packages[@]}"; do install -m 0644 "${package}" "${package_root}/"; done
install -m 0644 "${identities}" "${output}/package-identities.txt"
if [[ "${package_manager}" != apt ]]; then require_command createrepo_c; createrepo_c "${package_root}"; fi
printf 'component=docker-compose\npackageVersion=%s\nsoftwareVersion=%s\nosId=%s\nosVersion=%s\narchitecture=%s\n' "${component_version}" "${software_version}" "${system_id}" "${system_version}" "${host_arch}" >"${output}/bundle-info"
(cd "${output}" && find . -type f ! -name files.sha256 -print | sed 's#^./##' | sort | while IFS= read -r path; do sha256sum "${path}"; done) >"${output}/files.sha256"
printf 'Native Docker Compose offline Bundle prepared: %s\n' "${output}"
