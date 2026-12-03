#!/usr/bin/env bash
# shellcheck disable=SC2034
set -Eeuo pipefail
umask 027

component_id="nodejs"
component_name="Node.js"
package_version="1.0.19"
software_version="${SOFTWARE_VERSION:-22.23.5}"
install_dir="${INSTALL_DIR:-/usr/local/node}"
state_root="${ONEINSTACK_COMPONENT_STATE:-/var/lib/oneinstack/components}"
state_dir="${state_root}/${component_id}"
state_file="${state_dir}/installed.json"
install_mode="${ONEINSTACK_INSTALL_MODE:-center}"
offline_package_path="${ONEINSTACK_OFFLINE_PACKAGE_PATH:-}"
takeover_unmanaged_conflicts="${TAKEOVER_UNMANAGED_CONFLICTS:-false}"

script_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)"
component_root="$(cd -- "${script_dir}/.." && pwd -P)"
package_root="${component_root}"
artifact_root="${package_root}/artifacts"
profile_file="/etc/profile.d/nodejs.sh"
link_dir="/usr/local/bin"
architecture=""
system_id=""
system_version=""
glibc_version=""
route=""
artifact=""
artifact_name=""
artifact_url=""
artifact_sha256=""
transaction_dir=""
backup_dir=""
conflict_backup_dir=""
takeover_install_backup_dir=""
stage_dir=""
build_root=""
transaction_owned=false
transaction_pending="${state_dir}/.pending"

die() { printf 'ERROR: %s\n' "$*" >&2; exit 1; }

emit_progress() {
  local percent="$1" code="$2" message="$3" fd="${ONEINSTACK_PROGRESS_FD:-}"
  [[ "${fd}" =~ ^[0-9]+$ ]] || return 0
  message="${message//\\/\\\\}"
  message="${message//\"/\\\"}"
  message="${message//$'\n'/ }"
  {
    printf '{"type":"progress","percent":%s,"code":"%s","message":"%s"}\n' \
      "${percent}" "${code}" "${message}" >&"${fd}"
  } 2>/dev/null || true
}

require_root() { [[ "$(id -u)" -eq 0 ]] || die "This action must run as root."; }
require_command() { command -v "$1" >/dev/null 2>&1 || die "Required command not found: $1"; }

version_ge() {
  local actual="$1" required="$2"
  [[ "$(printf '%s\n%s\n' "${actual}" "${required}" | sort -V | head -n1)" == "${required}" ]]
}

validate_managed_path() {
  local value="$1" label="$2"
  [[ -n "${value}" && "${value}" == /* && "$(realpath -m -- "${value}")" == "${value}" ]] ||
    die "${label} must be a normalized absolute path."
  case "${value}" in
    *'"'*|*\\*|*'$'*|*'`'*|*[[:cntrl:]]*) die "${label} contains unsupported path characters." ;;
  esac
  case "${value}" in
    /|/bin|/sbin|/usr|/usr/bin|/usr/sbin|/usr/local|/usr/local/bin|/etc|/var|/data|/home|/root)
      die "${label} is too broad: ${value}" ;;
  esac
}

option_for_version() {
  [[ "${software_version}" == 22.23.5 ]] ||
    die "NODEJS_SECURITY_UPDATE_REQUIRED: select Node.js 22.23.5; historical Node.js 22.12.0 and end-of-life Node.js 16 are blocked for install/upgrade."
}

validate_conflict_policy() {
  case "${takeover_unmanaged_conflicts}" in
    true|false) ;;
    *) die "TAKEOVER_UNMANAGED_CONFLICTS must be true or false." ;;
  esac
}

state_value() {
  local key="$1"
  [[ -f "${state_file}" ]] || return 0
  sed -n "s/.*\"${key}\":\"\([^\"]*\)\".*/\1/p" "${state_file}" | head -n1
}

load_managed_install_dir() {
  local stored
  stored="$(state_value installDir || true)"
  [[ -n "${stored}" ]] || return 0
  if [[ -n "${INSTALL_DIR+x}" && "${INSTALL_DIR}" != "${stored}" ]]; then
    die "INSTALL_DIR differs from the managed installation directory; uninstall the existing runtime before changing it."
  fi
  install_dir="${stored}"
}

validate_inputs() {
  option_for_version
  validate_conflict_policy
  validate_managed_path "${state_root}" ONEINSTACK_COMPONENT_STATE
  validate_managed_path "${install_dir}" INSTALL_DIR
  case "${install_mode}" in
    center) package_root="${component_root}" ;;
    offline)
      [[ -n "${offline_package_path}" && "${offline_package_path}" == /* &&
        "$(realpath -m -- "${offline_package_path}")" == "${offline_package_path}" ]] ||
        die "ONEINSTACK_OFFLINE_PACKAGE_PATH must be a normalized absolute path."
      [[ -d "${offline_package_path}" ]] || die "Offline component bundle does not exist."
      package_root="${offline_package_path}"
      [[ -f "${package_root}/manifest.yaml" ]] || die "Offline bundle is missing manifest.yaml."
      [[ -f "${package_root}/files.sha256" ]] || die "Offline bundle is missing files.sha256."
      grep -Eq '^[[:space:]]+id:[[:space:]]+nodejs[[:space:]]*$' "${package_root}/manifest.yaml" ||
        die "Offline bundle manifest does not describe nodejs."
      grep -Eq '^[[:space:]]+version:[[:space:]]+1\.0\.19[[:space:]]*$' "${package_root}/manifest.yaml" ||
        die "Offline bundle package version does not match."
      (cd -- "${package_root}" && sha256sum --check --strict files.sha256 >/dev/null) ||
        die "Offline bundle checksum verification failed."
      ;;
    *) die "ONEINSTACK_INSTALL_MODE must be center or offline." ;;
  esac
  artifact_root="${package_root}/artifacts"
}

detect_host() {
  [[ -r /etc/os-release ]] || die "/etc/os-release is unavailable."
  # shellcheck disable=SC1091
  source /etc/os-release
  system_id="${ID,,}"
  system_version="${VERSION_ID:-}"
  case "$(uname -m)" in
    x86_64) architecture=amd64 ;;
    aarch64|arm64) architecture=arm64 ;;
    *) die "UNSUPPORTED_PLATFORM: unsupported host architecture: $(uname -m)" ;;
  esac
  case "${system_id}:${system_version}:${architecture}" in
    ubuntu:22.04:amd64|ubuntu:24.04:amd64|ubuntu:26.04:amd64|debian:12:amd64|rocky:9*:amd64|ubuntu:24.04:arm64) ;;
    centos:7*:*) die "UNSUPPORTED_PLATFORM: Node.js 22 requires kernel 4.18+ and glibc 2.28+; CentOS 7 is unsupported. Migrate the OS first; Node.js 16 is end-of-life and is not a security fallback." ;;
    *) die "UNSUPPORTED_PLATFORM: no qualified Node.js 22.23.5 lifecycle and offline dependency set for ${system_id} ${system_version} ${architecture}; select a Center-published verified platform." ;;
  esac
  glibc_version="$(getconf GNU_LIBC_VERSION 2>/dev/null | awk '{print $2}' || true)"
  if [[ ! "${glibc_version}" =~ ^[0-9]+\.[0-9]+$ ]] || ! version_ge "${glibc_version}" 2.28; then
    die "UNSUPPORTED_PLATFORM: official Node.js 22 requires GNU libc 2.28+."
  fi
  local kernel_version
  kernel_version="$(uname -r)"
  kernel_version="${kernel_version%%-*}"
  version_ge "${kernel_version}" 4.18 || die "UNSUPPORTED_PLATFORM: official Node.js 22 requires Linux kernel 4.18+."
  route=binary
  if [[ "${install_mode}" == offline ]]; then
    local pair
    [[ -f "${package_root}/bundle-info" ]] || die "Offline Node.js bundle identity is missing."
    for pair in "component=nodejs" "packageVersion=1.0.19" "softwareVersion=22.23.5" "osId=${system_id}" "osVersion=${system_version}" "architecture=${architecture}"; do
      grep -Fxq -- "${pair}" "${package_root}/bundle-info" || die "Offline Node.js bundle targets another package or platform."
    done
  fi
}

package_manager() {
  case "${system_id}:${system_version}" in
    ubuntu:*|debian:*) printf '%s\n' apt ;;
    centos:7*) printf '%s\n' yum ;;
    rhel:*|rocky:*|almalinux:*|ol:*|centos:*|centos-stream:*|fedora:*|amzn:*|anolis:*|opencloudos:*|openeuler:*)
      if command -v dnf >/dev/null 2>&1; then printf '%s\n' dnf; else printf '%s\n' yum; fi ;;
    sles:*|opensuse-leap:*|opensuse-tumbleweed:*|opensuse:*) printf '%s\n' zypper ;;
    *) die "No package manager mapping for ${system_id} ${system_version}." ;;
  esac
}

select_artifact() {
  case "${architecture}" in
    amd64)
      artifact_name=node-v22.23.5-linux-x64.tar.xz
      artifact_sha256=cdeb8670a0c81f51b4dc4ac61919f9b1ad917b304bf8221eb939570663d240f8 ;;
    arm64)
      artifact_name=node-v22.23.5-linux-arm64.tar.xz
      artifact_sha256=2babb9eb5264860d540849f4b064a6fbdebcdc323657d9d382ce23d313fd5e09 ;;
    *) die "No qualified Node.js artifact for ${architecture}." ;;
  esac
  artifact_url="https://nodejs.org/dist/v22.23.5/${artifact_name}"
}

offline_artifact_path() {
  printf '%s\n' "${artifact_root}/${architecture}/${artifact_name}"
}

verify_artifact() {
  [[ -f "${artifact}" ]] || die "Node.js artifact is missing: ${artifact}"
  printf '%s  %s\n' "${artifact_sha256}" "${artifact}" | sha256sum --check --status ||
    die "Node.js artifact checksum mismatch."
}

resolve_artifact() {
  if [[ "${install_mode}" == offline ]]; then
    artifact="$(offline_artifact_path)"
  else
    [[ -n "${transaction_dir}" && -d "${transaction_dir}" ]] || die "Node.js artifact download transaction is not ready."
    require_command curl
    artifact="${transaction_dir}/${artifact_name}"
    emit_progress 25 artifact_download "Downloading the pinned Node.js ${software_version} artifact"
    curl --proto '=https' --tlsv1.2 --fail --location --retry 3 --connect-timeout 20 \
      --output "${artifact}" "${artifact_url}"
  fi
  verify_artifact
  emit_progress 30 artifact_verified "Pinned Node.js artifact SHA-256 verified"
}

check_entrypoint_conflicts() {
  local name link target
  for name in node npm npx corepack nodejs; do
    link="${link_dir}/${name}"
    [[ -e "${link}" || -L "${link}" ]] || continue
    is_managed_entrypoint "${name}" && continue
    target=""
    [[ -L "${link}" ]] && target="$(readlink -- "${link}")"
    [[ "${takeover_unmanaged_conflicts}" == true ]] ||
      die "Refusing to replace unmanaged ${link}${target:+ (target: ${target})}. Set TAKEOVER_UNMANAGED_CONFLICTS=true only after approving a backup."
  done
  if [[ -e "${profile_file}" || -L "${profile_file}" ]]; then
    if ! is_managed_profile; then
      [[ "${takeover_unmanaged_conflicts}" == true ]] ||
        die "Refusing to replace unmanaged ${profile_file}. Set TAKEOVER_UNMANAGED_CONFLICTS=true only after approving a backup."
    fi
  fi
}

is_managed_entrypoint() {
  local name="$1" link="${link_dir}/$1" target=""
  [[ -f "${state_file}" ]] || return 1
  [[ -L "${link}" ]] || return 1
  target="$(readlink -- "${link}")"
  [[ "${target}" == "${install_dir}/bin/${name}" ]]
}

is_managed_profile() {
  [[ -f "${state_file}" ]] && has_managed_profile
}

has_managed_profile() {
  [[ -f "${profile_file}" && ! -L "${profile_file}" ]] &&
    grep -Fq '# OneinStack managed Node.js PATH' "${profile_file}"
}

backup_conflict_path() {
  local source_path="$1" backup_name="$2" backup_path
  [[ -e "${source_path}" || -L "${source_path}" ]] || return 0
  [[ -n "${conflict_backup_dir}" ]] || die "Node.js conflict backup transaction is not ready."
  backup_path="${conflict_backup_dir}/${backup_name}"
  [[ ! -e "${backup_path}" && ! -L "${backup_path}" ]] ||
    die "Node.js conflict backup already exists: ${backup_path}"
  cp -a -- "${source_path}" "${backup_path}"
}

backup_unmanaged_conflicts() {
  local name link
  [[ "${takeover_unmanaged_conflicts}" == true ]] || return 0
  if [[ -z "${conflict_backup_dir}" ]]; then
    conflict_backup_dir="$(mktemp -d "${state_dir}/.conflict-backup.XXXXXX")"
    printf '%s\n' "${conflict_backup_dir}" >"${transaction_dir}/created-conflict-backup"
  fi
  for name in node npm npx corepack nodejs; do
    link="${link_dir}/${name}"
    if [[ -e "${link}" || -L "${link}" ]] && ! is_managed_entrypoint "${name}"; then
      backup_conflict_path "${link}" "${name}"
    fi
  done
  if [[ -e "${profile_file}" || -L "${profile_file}" ]] && ! is_managed_profile; then
    backup_conflict_path "${profile_file}" nodejs.sh
  fi
  if [[ -f "${transaction_dir}/created-conflict-backup" && -z "$(find "${conflict_backup_dir}" -mindepth 1 -maxdepth 1 -print -quit)" ]]; then
    rmdir -- "${conflict_backup_dir}"
    rm -f -- "${transaction_dir}/created-conflict-backup"
    conflict_backup_dir=""
  fi
}



load_persisted_conflict_backup() {
  local stored
  stored="$(state_value conflictBackupDir || true)"
  [[ -n "${stored}" ]] || return 0
  case "${stored}" in
    "${state_dir}"/.conflict-backup.*) ;;
    *) die "Managed Node.js conflict backup path is invalid." ;;
  esac
  [[ -d "${stored}" ]] || die "Managed Node.js conflict backup is missing: ${stored}"
  conflict_backup_dir="${stored}"
}

load_persisted_takeover_install_backup() {
  local stored parent stored_parent stored_name
  stored="$(state_value takeoverInstallBackupDir || true)"
  [[ -n "${stored}" ]] || return 0
  parent="$(dirname -- "${install_dir}")"
  stored_parent="$(dirname -- "${stored}")"
  stored_name="$(basename -- "${stored}")"
  [[ "${stored}" == /* && "$(realpath -m -- "${stored}")" == "${stored}" && "${stored_parent}" == "${parent}" ]] ||
    die "Managed Node.js takeover backup path is invalid."
  case "${stored_name}" in
    .nodejs-conflict-backup.*) ;;
    *) die "Managed Node.js takeover backup path is invalid." ;;
  esac
  [[ -d "${stored}" ]] || die "Managed Node.js takeover backup is missing: ${stored}"
  [[ -e "${stored}/runtime" || -L "${stored}/runtime" ]] ||
    die "Managed Node.js takeover backup does not contain the original installation."
  takeover_install_backup_dir="${stored}"
}

restore_takeover_install_backup() {
  local backup_path
  [[ -n "${takeover_install_backup_dir}" ]] || return 0
  backup_path="${takeover_install_backup_dir}/runtime"
  [[ -e "${backup_path}" || -L "${backup_path}" ]] || {
    printf 'ERROR: Node.js takeover backup is incomplete: %s\n' "${takeover_install_backup_dir}" >&2
    return 1
  }
  if [[ -e "${install_dir}" || -L "${install_dir}" ]]; then
    rm -rf -- "${install_dir}" || return 1
  fi
  mv -- "${backup_path}" "${install_dir}" || return 1
  rmdir -- "${takeover_install_backup_dir}" 2>/dev/null || true
  takeover_install_backup_dir=""
}

restore_conflict_backups() {
  local name link backup_path restore_failed=false
  [[ -n "${conflict_backup_dir}" && -d "${conflict_backup_dir}" ]] || return 0
  for name in node npm npx corepack nodejs; do
    link="${link_dir}/${name}"
    backup_path="${conflict_backup_dir}/${name}"
    [[ -e "${backup_path}" || -L "${backup_path}" ]] || continue
    if [[ -e "${link}" || -L "${link}" ]]; then
      is_managed_entrypoint "${name}" || {
        printf 'WARNING: preserving changed %s; skipped conflict backup restore.\n' "${link}" >&2
        restore_failed=true
        continue
      }
      rm -f -- "${link}" || restore_failed=true
    fi
    install -d -m 0755 -- "${link_dir}" || restore_failed=true
    cp -a -- "${backup_path}" "${link}" || restore_failed=true
  done
  backup_path="${conflict_backup_dir}/nodejs.sh"
  if [[ -e "${backup_path}" || -L "${backup_path}" ]]; then
    if [[ -e "${profile_file}" || -L "${profile_file}" ]]; then
      if is_managed_profile; then
        rm -f -- "${profile_file}" || restore_failed=true
      else
        printf 'WARNING: preserving changed %s; skipped conflict backup restore.\n' "${profile_file}" >&2
        restore_failed=true
      fi
    fi
    if [[ ! -e "${profile_file}" && ! -L "${profile_file}" ]]; then
      install -d -m 0755 -- "$(dirname -- "${profile_file}")" || restore_failed=true
      cp -a -- "${backup_path}" "${profile_file}" || restore_failed=true
    fi
  fi
  [[ "${restore_failed}" == false ]]
}



offline_dependency_dir() {
  printf '%s\n' "${package_root}/packages/${system_id}/${system_version}/${architecture}"
}

install_apt_runtime_dependencies() (
  set -Eeuo pipefail
  local dependency_dir="$1" local_repo package index=0
  require_command dpkg-deb
  local_repo="$(mktemp -d /var/tmp/oneinstack-nodejs-apt.XXXXXX)"
  trap 'rm -rf -- "${local_repo}"' EXIT
  chmod 0755 -- "${local_repo}"
  install -d -m 0755 -- "${local_repo}/lists/partial" "${local_repo}/archives/partial"
  : >"${local_repo}/Packages"
  shopt -s nullglob
  local -a packages=("${dependency_dir}/"*.deb)
  ((${#packages[@]} > 0)) || die "Offline APT runtime dependency set is empty."
  for package in "${packages[@]}"; do
    index=$((index + 1))
    install -m 0644 -- "${package}" "${local_repo}/${index}.deb"
    dpkg-deb --field "${local_repo}/${index}.deb" >>"${local_repo}/Packages"
    printf 'Filename: ./%s.deb\nSize: %s\nSHA256: %s\n\n' "${index}" \
      "$(stat -c '%s' -- "${local_repo}/${index}.deb")" \
      "$(sha256sum "${local_repo}/${index}.deb" | awk '{print $1}')" >>"${local_repo}/Packages"
  done
  # Only checksummed local files become candidates. Keep the administrator's
  # repositories and lists untouched and let APT retain installed dependencies
  # that already satisfy the runtime, rather than upgrading every bundled .deb.
  printf 'deb [trusted=yes] file:%s ./\n' "${local_repo}" >"${local_repo}/sources.list"
  local -a apt_options=(
    -o "Dir::Etc::sourcelist=${local_repo}/sources.list"
    -o Dir::Etc::sourceparts=-
    -o "Dir::State::lists=${local_repo}/lists"
    -o "Dir::Cache::archives=${local_repo}/archives"
    -o Acquire::Languages=none
    -o APT::Get::List-Cleanup=false
  )
  apt-get "${apt_options[@]}" update
  DEBIAN_FRONTEND=noninteractive apt-get "${apt_options[@]}" install -y --no-install-recommends --no-remove \
    ca-certificates tar xz-utils libstdc++6 libgcc-s1
)

install_local_dependencies() {
  local manager="$1" dependency_dir="$2"
  shopt -s nullglob
  local packages=("${dependency_dir}"/*.deb "${dependency_dir}"/*.rpm)
  ((${#packages[@]} > 0)) || die "Offline dependency bundle is empty for ${system_id} ${system_version} ${architecture}."
  case "${manager}" in
    apt) install_apt_runtime_dependencies "${dependency_dir}" ;;
    dnf) dnf --disablerepo='*' --setopt=install_weak_deps=False install -y "${packages[@]}" ;;
    yum) yum --disablerepo='*' localinstall -y "${packages[@]}" ;;
    zypper) zypper --non-interactive --no-refresh install --no-recommends "${packages[@]}" ;;
    *) die "Unsupported package manager: ${manager}" ;;
  esac
}



install_runtime_dependencies() {
  local manager dependency_dir
  manager="$(package_manager)"
  dependency_dir="$(offline_dependency_dir)"
  if [[ "${install_mode}" == offline ]]; then
    [[ -d "${dependency_dir}" ]] || die "Offline runtime dependencies are missing for ${system_id} ${system_version} ${architecture}."
    install_local_dependencies "${manager}" "${dependency_dir}"
    return 0
  fi
  case "${manager}" in
    apt)
      apt-get update
      DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends ca-certificates curl tar xz-utils libstdc++6 libgcc-s1 ;;
    dnf)
      local -a runtime_packages=(ca-certificates tar xz libstdc++ libgcc)
      command -v curl >/dev/null 2>&1 || runtime_packages+=(curl)
      dnf install -y "${runtime_packages[@]}" ;;
    *) die "No qualified Node.js runtime dependency implementation for ${manager}." ;;
  esac
}

verify_runtime_dir() {
  local runtime_dir="$1" actual npm_version
  [[ -x "${runtime_dir}/bin/node" && -x "${runtime_dir}/bin/npm" && -x "${runtime_dir}/bin/npx" ]] || return 1
  actual="$("${runtime_dir}/bin/node" --version 2>/dev/null || true)"
  [[ "${actual}" == "v${software_version}" ]] || return 1
  npm_version="$(PATH="${runtime_dir}/bin:${PATH:-}" "${runtime_dir}/bin/npm" --version 2>/dev/null || true)"
  [[ "${npm_version}" == 10.9.9 ]] || return 1
  "${runtime_dir}/bin/node" -e 'if (process.versions.modules !== "127" || !require("node:crypto").randomBytes(16).length) process.exit(1)' || return 1
}

verify_installed() { verify_runtime_dir "${install_dir}"; }

prepare_transaction() {
  check_entrypoint_conflicts
  if [[ -f "${state_file}" ]]; then
    load_persisted_conflict_backup
    load_persisted_takeover_install_backup
    local previous_version
    previous_version="$(state_value softwareVersion)"
    [[ "${previous_version}" == 22.* ]] || die "NODEJS_MAJOR_MIGRATION_REQUIRED: automatic major upgrades are not qualified; preserve this runtime and migrate applications explicitly before switching to Node.js 22."
    version_ge "${software_version}" "${previous_version}" || die "Refusing to downgrade the managed Node.js runtime."
  elif [[ -e "${install_dir}" || -L "${install_dir}" ]]; then
    [[ "${takeover_unmanaged_conflicts}" == true ]] || die "Unmanaged Node.js prefix requires explicit takeover."
  fi
  [[ ! -L "${install_dir}" ]] || die "Refusing to replace a symlink installation directory."
  install -d -m 0700 -- "${state_dir}"
  [[ ! -L "${state_dir}" ]] || die "Node.js state directory cannot be a symlink."
  mkdir -m 0700 -- "${transaction_pending}" || die "NODEJS_RECOVERY_PENDING: verify or roll back the pending Node.js transaction before retrying."
  transaction_dir="${transaction_pending}"
  transaction_owned=true
  printf '%s\n' "${install_dir}" >"${transaction_dir}/install-dir"
  printf '%s\n' "${ONEINSTACK_TASK_ID:-}" >"${transaction_dir}/owner"
  [[ ! -f "${state_file}" ]] || cp -a -- "${state_file}" "${transaction_dir}/previous-state"
  install -d -m 0700 -- "${transaction_dir}/entries"
  local name link
  for name in node npm npx corepack nodejs; do
    link="${link_dir}/${name}"
    if [[ -e "${link}" || -L "${link}" ]]; then
      [[ ! -d "${link}" || -L "${link}" ]] || die "Global Node.js entrypoint is a directory: ${link}"
      cp -a -- "${link}" "${transaction_dir}/entries/${name}"
    fi
  done
  if [[ -e "${profile_file}" || -L "${profile_file}" ]]; then
    [[ ! -d "${profile_file}" || -L "${profile_file}" ]] || die "Node.js profile is a directory."
    cp -a -- "${profile_file}" "${transaction_dir}/previous-profile"
  fi
  if [[ -e "${install_dir}" ]]; then
    stat -c '%d:%i' -- "${install_dir}" >"${transaction_dir}/previous-identity"
  fi
  : >"${transaction_dir}/prepared"
  backup_unmanaged_conflicts
  if [[ -e "${install_dir}" ]]; then
    if [[ -f "${state_file}" ]]; then
      backup_dir="$(mktemp -d "$(dirname -- "${install_dir}")/.nodejs-backup.XXXXXX")"
      rmdir -- "${backup_dir}"
      printf '%s\n' "${backup_dir}" >"${transaction_dir}/runtime-backup"
    else
      takeover_install_backup_dir="$(mktemp -d "$(dirname -- "${install_dir}")/.nodejs-conflict-backup.XXXXXX")"
      backup_dir="${takeover_install_backup_dir}/runtime"
      printf '%s\n' "${takeover_install_backup_dir}" >"${transaction_dir}/created-takeover-backup"
      printf '%s\n' "${backup_dir}" >"${transaction_dir}/runtime-backup"
    fi
    mv -- "${install_dir}" "${backup_dir}"
  fi
  build_root="$(mktemp -d "$(dirname -- "${install_dir}")/.nodejs-build.XXXXXX")"
  printf '%s\n' "${build_root}" >"${transaction_dir}/build-root"
  stage_dir="${build_root}/install"
}

remove_entrypoints() {
  local name link target expected
  for name in node npm npx corepack nodejs; do
    link="${link_dir}/${name}"
    [[ -L "${link}" ]] || continue
    target="$(readlink -- "${link}")"
    expected="${install_dir}/bin/${name}"
    [[ "${target}" == "${expected}" ]] && rm -f -- "${link}"
  done
}

configure_entrypoints() {
  local name link
  install -d -m 0755 -- "${link_dir}"
  for name in node npm npx corepack nodejs; do
    [[ -x "${install_dir}/bin/${name}" ]] || continue
    link="${link_dir}/${name}"
    if [[ -e "${link}" || -L "${link}" ]]; then
      if [[ -L "${link}" && "$(readlink -- "${link}")" == "${install_dir}/bin/${name}" ]]; then
        continue
      fi
      [[ "${takeover_unmanaged_conflicts}" == true ]] ||
        die "Refusing to replace unmanaged ${link}."
      rm -f -- "${link}"
      ln -s -- "${install_dir}/bin/${name}" "${link}"
    else
      ln -s -- "${install_dir}/bin/${name}" "${link}"
    fi
  done
  local temporary_profile
  temporary_profile="${profile_file}.tmp.$$"
  printf '%s\n' '# OneinStack managed Node.js PATH' "export PATH=\"${install_dir}/bin:\${PATH}\"" >"${temporary_profile}"
  chmod 0644 -- "${temporary_profile}"
  cp -a -- "${temporary_profile}" "${transaction_dir}/new-profile"
  mv -f -- "${temporary_profile}" "${profile_file}"
}

same_snapshot_path() {
  local current="$1" snapshot="$2"
  if [[ -L "${current}" && -L "${snapshot}" ]]; then
    [[ "$(readlink -- "${current}")" == "$(readlink -- "${snapshot}")" ]]
  else
    [[ -f "${current}" && ! -L "${current}" && -f "${snapshot}" && ! -L "${snapshot}" ]] && cmp -s -- "${current}" "${snapshot}"
  fi
}

load_pending_transaction() {
  [[ -d "${transaction_pending}" && ! -L "${transaction_pending}" ]] || die "NODEJS_RECOVERY_PENDING: invalid transaction directory."
  transaction_dir="${transaction_pending}"
  [[ "$(stat -c '%u:%a' -- "${transaction_dir}")" == 0:700 ]] || die "Unsafe Node.js transaction ownership or permissions."
  local stored owner
  stored="$(cat -- "${transaction_dir}/install-dir")"
  validate_managed_path "${stored}" INSTALL_DIR
  [[ -z "${INSTALL_DIR+x}" || "${INSTALL_DIR}" == "${stored}" ]] || die "Pending Node.js transaction uses another INSTALL_DIR."
  install_dir="${stored}"
  owner="$(cat -- "${transaction_dir}/owner")"
  [[ -z "${ONEINSTACK_TASK_ID:-}" || "${ONEINSTACK_TASK_ID}" == "${owner}" ]] || die "Pending Node.js transaction belongs to another task."
  backup_dir=""
  if [[ -f "${transaction_dir}/runtime-backup" ]]; then
    backup_dir="$(cat -- "${transaction_dir}/runtime-backup")"
    validate_managed_path "${backup_dir}" runtime-backup
    case "${backup_dir}" in
      "$(dirname -- "${install_dir}")"/.nodejs-backup.*|"$(dirname -- "${install_dir}")"/.nodejs-conflict-backup.*/runtime) ;;
      *) die "Unsafe Node.js runtime backup path." ;;
    esac
  fi
  build_root=""
  if [[ -f "${transaction_dir}/build-root" ]]; then
    build_root="$(cat -- "${transaction_dir}/build-root")"
    validate_managed_path "${build_root}" build-root
    [[ "$(dirname -- "${build_root}")" == "$(dirname -- "${install_dir}")" && "$(basename -- "${build_root}")" == .nodejs-build.* ]] || die "Unsafe Node.js build path."
  fi
}

restore_transaction_entry() {
  local current="$1" snapshot="$2" managed_target="${3:-}"
  if [[ -e "${current}" || -L "${current}" ]]; then
    if same_snapshot_path "${current}" "${snapshot}"; then return 0; fi
    if [[ -n "${managed_target}" && -L "${current}" && "$(readlink -- "${current}")" == "${managed_target}" ]] ||
      { [[ "${current}" == "${profile_file}" ]] && same_snapshot_path "${current}" "${transaction_dir}/new-profile"; }; then
      rm -f -- "${current}" || return 1
    else
      printf 'ERROR: preserving changed path during Node.js recovery: %s\n' "${current}" >&2
      return 1
    fi
  fi
  if [[ -e "${snapshot}" || -L "${snapshot}" ]]; then cp -a -- "${snapshot}" "${current}" || return 1; fi
  return 0
}

remove_created_backup() {
  local marker="$1" prefix="$2" created
  [[ -f "${transaction_dir}/${marker}" ]] || return 0
  created="$(cat -- "${transaction_dir}/${marker}")"
  validate_managed_path "${created}" "${marker}"
  [[ "$(dirname -- "${created}")" == "$(dirname -- "${prefix}")" && "$(basename -- "${created}")" == "$(basename -- "${prefix}")"* && ! -L "${created}" ]] || die "Unsafe Node.js conflict backup path."
  rm -rf -- "${created}"
}

rollback_transaction() {
  [[ -n "${transaction_dir}" && -d "${transaction_dir}" ]] || return 0
  if [[ ! -f "${transaction_dir}/prepared" ]]; then
    rm -rf -- "${transaction_dir}"
    transaction_owned=false
    return 0
  fi
  load_pending_transaction
  if [[ -f "${transaction_dir}/committed" ]]; then commit_transaction; return 0; fi
  local rollback_failed=false current_identity="" previous_identity="" new_identity="" name
  [[ ! -f "${transaction_dir}/previous-identity" ]] || previous_identity="$(cat -- "${transaction_dir}/previous-identity")"
  [[ ! -f "${transaction_dir}/new-identity" ]] || new_identity="$(cat -- "${transaction_dir}/new-identity")"
  if [[ -e "${install_dir}" || -L "${install_dir}" ]]; then
    current_identity="$(stat -c '%d:%i' -- "${install_dir}")"
    if [[ -n "${new_identity}" && "${current_identity}" == "${new_identity}" ]]; then
      rm -rf -- "${install_dir}" || rollback_failed=true
    elif [[ -z "${previous_identity}" || "${current_identity}" != "${previous_identity}" ]]; then
      printf 'ERROR: preserving changed Node.js prefix; recovery artifacts retained.\n' >&2
      return 1
    fi
  fi
  if [[ -n "${backup_dir}" && ( -e "${backup_dir}" || -L "${backup_dir}" ) ]]; then
    [[ ! -e "${install_dir}" && ! -L "${install_dir}" ]] && mv -- "${backup_dir}" "${install_dir}" || rollback_failed=true
  elif [[ -n "${previous_identity}" ]]; then
    [[ -e "${install_dir}" && "$(stat -c '%d:%i' -- "${install_dir}")" == "${previous_identity}" ]] || rollback_failed=true
  fi
  [[ "${rollback_failed}" == false ]] || return 1
  for name in node npm npx corepack nodejs; do
    restore_transaction_entry "${link_dir}/${name}" "${transaction_dir}/entries/${name}" "${install_dir}/bin/${name}" || rollback_failed=true
  done
  restore_transaction_entry "${profile_file}" "${transaction_dir}/previous-profile" || rollback_failed=true
  [[ "${rollback_failed}" == false ]] || return 1
  if [[ -f "${transaction_dir}/previous-state" ]]; then
    cp -a -- "${transaction_dir}/previous-state" "${state_file}" || return 1
  else
    rm -f -- "${state_file}" || return 1
  fi
  [[ -z "${build_root}" ]] || rm -rf -- "${build_root}"
  remove_created_backup created-conflict-backup "${state_dir}/.conflict-backup."
  remove_created_backup created-takeover-backup "$(dirname -- "${install_dir}")/.nodejs-conflict-backup."
  rm -rf -- "${transaction_dir}"
  transaction_owned=false
  emit_progress 100 rollback_completed "Previous Node.js runtime, npm globals, entrypoints and state restored"
}

commit_transaction() {
  load_pending_transaction
  [[ -f "${transaction_dir}/ready" ]] || die "Node.js transaction has not completed activation."
  : >"${transaction_dir}/committed"
  transaction_owned=false
  if [[ -n "${backup_dir}" && ! -f "${transaction_dir}/created-takeover-backup" ]]; then rm -rf -- "${backup_dir}"; fi
  [[ -z "${build_root}" ]] || rm -rf -- "${build_root}"
  rm -rf -- "${transaction_dir}"
  transaction_owned=false
}

preserve_global_packages() {
  [[ -f "${transaction_dir}/previous-state" && -d "${backup_dir}" ]] || return 0
  local entry name target
  shopt -s nullglob dotglob
  install -d -m 0755 -- "${stage_dir}/lib/node_modules"
  for entry in "${backup_dir}/lib/node_modules/"*; do
    name="$(basename -- "${entry}")"
    [[ "${name}" != npm && "${name}" != corepack ]] || continue
    [[ ! -e "${stage_dir}/lib/node_modules/${name}" && ! -L "${stage_dir}/lib/node_modules/${name}" ]] || die "Global npm package conflicts with the new runtime: ${name}"
    cp -a -- "${entry}" "${stage_dir}/lib/node_modules/${name}"
  done
  for entry in "${backup_dir}/bin/"*; do
    name="$(basename -- "${entry}")"
    case "${name}" in node|npm|npx|corepack|nodejs) continue ;; esac
    [[ ! -e "${stage_dir}/bin/${name}" && ! -L "${stage_dir}/bin/${name}" ]] || die "Global npm executable conflicts with the new runtime: ${name}"
    if [[ -L "${entry}" ]]; then
      target="$(readlink -- "${entry}")"
      case "${target}" in
        ../lib/node_modules/*|"${install_dir}"/lib/node_modules/*) ;;
        *) die "Cannot safely migrate global executable ${name}: unsupported target ${target}. Preserve the old runtime and migrate it explicitly." ;;
      esac
    fi
    cp -a -- "${entry}" "${stage_dir}/bin/${name}"
  done
  if [[ -d "${backup_dir}/etc" ]]; then cp -a -- "${backup_dir}/etc" "${stage_dir}/"; fi
  shopt -u dotglob
}

cleanup_transaction() {
  local status="$?"
  trap - EXIT
  if [[ "${status}" -ne 0 && "${transaction_owned}" == true ]]; then
    if ! rollback_transaction; then
      printf 'ERROR: Node.js rollback incomplete; pending transaction retained at %s.\n' "${transaction_dir}" >&2
    fi
  fi
  exit "${status}"
}

write_state() {
  local temporary
  install -d -m 0700 -- "${state_dir}"
  temporary="$(mktemp "${state_dir}/.installed.json.XXXXXX")"
  cat >"${temporary}" <<EOF
{
  "component":"${component_id}",
  "packageVersion":"${package_version}",
  "softwareVersion":"${software_version}",
  "runtimeVersion":"v${software_version}",
  "installDir":"${install_dir}",
  "system":"${system_id}",
  "systemVersion":"${system_version}",
  "architecture":"${architecture}",
  "route":"${route}",
  "artifactSHA256":"${artifact_sha256}",
  "conflictBackupDir":"${conflict_backup_dir}",
  "takeoverInstallBackupDir":"${takeover_install_backup_dir}"
}
EOF
  chmod 0600 -- "${temporary}"
  mv -f -- "${temporary}" "${state_file}"
}

check_common_commands() {
  local command_name
  for command_name in awk basename cat chmod cmp cp df dirname find getconf grep head id install ln mkdir mktemp mv readlink realpath rm rmdir sed sha256sum sort stat tar uname; do
    require_command "${command_name}"
  done
}
