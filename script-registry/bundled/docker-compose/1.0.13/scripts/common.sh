#!/usr/bin/env bash
set -Eeuo pipefail
umask 027
component_id="docker-compose"
software_version="${SOFTWARE_VERSION:-5.8.1}"
component_version="1.0.13"
state_root="${ONEINSTACK_COMPONENT_STATE:-/var/lib/oneinstack/components}"
state_dir="${state_root}/${component_id}"
migration_dir="${state_dir}/migration"
pending_file="${state_dir}/install-pending"
component_root="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
managed_root="/usr/local/lib/oneinstack/docker-compose"
version_root="${managed_root}/${software_version}-oneinstack-security1-r5"
plugin_dir="/usr/local/lib/docker/cli-plugins"
plugin_path="${plugin_dir}/docker-compose"
engine_bin="/usr/local/lib/oneinstack/docker/29.10.1-oneinstack-security1-r5/bin"
host_arch=""; system_id=""; system_version=""; package_manager=""
install_mode="${ONEINSTACK_INSTALL_MODE:-center}"
offline_package_path="${ONEINSTACK_OFFLINE_PACKAGE_PATH:-}"
artifact_name=""; artifact_sha256=""; artifact_url=""; artifact_path=""; artifact_temp_path=""
candidate_root=""; install_transaction_owned=false

die() { printf 'ERROR: %s\n' "$*" >&2; exit 1; }

emit_progress() {
  local percent="$1" code="$2" message="$3" fd="${ONEINSTACK_PROGRESS_FD:-}"
  [[ "${fd}" =~ ^[0-9]+$ ]] || return 0
  message="${message//\\/\\\\}"; message="${message//\"/\\\"}"; message="${message//$'\n'/ }"
  {
    printf '{"type":"progress","percent":%s,"code":"%s","message":"%s"}\n' \
      "${percent}" "${code}" "${message}" >&"${fd}"
  } 2>/dev/null || true
}

require_root() { [[ "$(id -u)" -eq 0 ]] || die "This action must run as root."; }

require_command() { command -v "$1" >/dev/null 2>&1 || die "Required command not found: $1"; }

select_package_manager() {
  case "${system_id}" in
    ubuntu|debian) package_manager="apt" ;;
    centos)
      if [[ "${system_version%%.*}" == "7" ]]; then package_manager="yum"; else package_manager="dnf"; fi
      ;;
    rhel|rocky|almalinux|ol|fedora|amzn) package_manager="dnf" ;;
    sles|opensuse-leap|opensuse-tumbleweed) package_manager="zypper" ;;
    *) die "No supported package manager for ${system_id}." ;;
  esac
  require_command "${package_manager}"
}

check_host() {
  [[ -r /etc/os-release ]] || die "/etc/os-release is unavailable."
  # shellcheck disable=SC1091
  source /etc/os-release
  system_id="${ID:-}"
  system_version="${VERSION_ID:-}"
  case "${system_id}:${system_version}" in
    ubuntu:22.04|ubuntu:24.04|ubuntu:26.04|debian:11|debian:12|debian:13) ;;
    rhel:8*|rhel:9*|rhel:10*|rocky:8*|rocky:9*|rocky:10*|almalinux:8*|almalinux:9*|almalinux:10*|ol:8*|ol:9*|ol:10*) ;;
    centos:7*|centos:8*|centos:9*|centos:10*) ;;
    fedora:*) ;;
    amzn:2023) ;;
    sles:*|opensuse-leap:*|opensuse-tumbleweed:*) ;;
    *) die "Unsupported Linux release: ${system_id:-unknown} ${system_version:-unknown}" ;;
  esac
  map_host_arch
  select_package_manager
}

offline_package_dir() {
  [[ -n "${offline_package_path}" ]] || die "Offline installation requires ONEINSTACK_OFFLINE_PACKAGE_PATH."
  printf '%s/packages/%s/%s/%s\n' "${offline_package_path}" "${system_id}" "${system_version}" "${host_arch}"
}

install_host_dependencies() {
  if [[ "${install_mode}" == "offline" ]]; then
    install_host_dependencies_offline
  else
    install_host_dependencies_online
  fi
  local command
  while IFS= read -r command; do
    require_command "${command}"
  done < <(required_host_commands)
}

artifact_checksum() { sha256sum -- "$1" | awk '{print $1}'; }

download_artifact() {
  local target="$1" attempt status http_status
  # Use a shell retry loop for older curl versions (including CentOS 7).
  # curl --retry alone does not retry TLS handshake/connection reset errors.
  for attempt in 1 2 3; do
    if http_status="$(curl --proto '=https' --proto-redir '=https' --tlsv1.2 \
      --fail --location --retry 0 --connect-timeout 20 --max-time 300 \
      --write-out '%{http_code}' -o "${target}" "${artifact_url}")"; then
      return 0
    else
      status="$?"
    fi
    case "${status}" in
      5|6|7|18|28|35|52|55|56) ;;
      22)
        case "${http_status}" in
          408|429|500|502|503|504) ;;
          *) break ;;
        esac
        ;;
      *) break ;;
    esac
    [[ "${attempt}" -lt 3 ]] || break
    emit_progress 35 artifact.download.retrying \
      "Docker Compose artifact download failed (curl ${status}); retrying after attempt ${attempt}/3"
    sleep "${attempt}"
  done
  emit_progress 35 artifact.download.failed "Docker Compose artifact download failed (curl ${status})"
  printf 'ERROR: ARTIFACT_DOWNLOAD_FAILED: Docker Compose %s download from the pinned project SDK source failed after %s/3 attempts (curl %s, HTTP %s). Check host DNS, HTTPS connectivity and proxy settings, or use a verified offline Bundle.\n' \
    "${software_version}" "${attempt}" "${status}" "${http_status:-000}" >&2
  return "${status}"
}

cleanup_artifact() {
  [[ -z "${artifact_temp_path}" ]] || rm -f -- "${artifact_temp_path}"
  artifact_temp_path=""
}

validate_task_id() {
  [[ "${ONEINSTACK_TASK_ID:-}" =~ ^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$ ]] || die "COMPOSE_TASK_ID_REQUIRED: use the original Panel task identity for installation, verification and recovery."
}

validate_inputs() {
  [[ "${software_version}" == "5.8.1" ]] || die "COMPOSE_SECURITY_UPDATE_REQUIRED: select the pinned Docker Compose5.8.1 security SDK."
  [[ "${install_mode}" == center || "${install_mode}" == offline ]] || die "ONEINSTACK_INSTALL_MODE must be center or offline."
  [[ "${state_root}" == /* && "$(realpath -m -- "${state_root}")" == "${state_root}" && ! -L "${state_root}" && ! -L "${state_dir}" ]] || die "Component state must be a normalized absolute directory, not a symlink."
  case "${state_root}" in /|/var|/var/lib|/var/lib/oneinstack|/etc|/etc/*|/usr|/usr/*|/run|/run/*|/bin|/bin/*|/sbin|/sbin/*|/lib|/lib/*|/lib64|/lib64/*|/proc|/proc/*|/sys|/sys/*|/dev|/dev/*|/boot|/boot/*|/var/lib/docker|/var/lib/docker/*|/var/lib/containerd|/var/lib/containerd/*) die "Component state cannot overlap system paths or Docker/containerd data.";; esac
}

require_no_pending_transaction() {
  [[ ! -e "${pending_file}" && ! -L "${pending_file}" && ! -e "${migration_dir}" && ! -L "${migration_dir}" ]] || die "COMPOSE_RECOVERY_PENDING: verify or restore the original unfinished task before another install or uninstall."
}

begin_install_transaction() {
  validate_task_id
  require_no_pending_transaction
  install -d -m 0700 "${state_dir}"
  (umask 077; set -o noclobber; printf '%s\n' "${ONEINSTACK_TASK_ID}" >"${pending_file}") || die "COMPOSE_RECOVERY_PENDING: transaction reservation exists."
  install_transaction_owned=true
}

validate_recovery_owner() {
  local root="$1" owner=""
  [[ ! -L "${root}" && -f "${root}/transaction-version" && -f "${root}/task-id" ]] || die "COMPOSE_LEGACY_RECOVERY_REQUIRED: use the original pinned task for legacy recovery metadata."
  IFS= read -r owner <"${root}/task-id"
  [[ "${owner}" == "${ONEINSTACK_TASK_ID:-}" && -n "${owner}" ]] || die "COMPOSE_RECOVERY_OWNERSHIP_MISMATCH: recovery point belongs to another task."
}

acquire_action_lock() {
  require_command flock
  [[ ! -L "${state_dir}/action.lock" ]] || die "Compose action lock cannot be a symlink."
  install -d -m 0700 "${state_dir}"
  exec 9>"${state_dir}/action.lock"
  flock -w 30 9 || die "COMPOSE_ACTION_BUSY: another Compose action is running."
}
map_host_arch() {
  case "$(uname -m)" in x86_64) host_arch=amd64;; aarch64|arm64) host_arch=arm64;; *) die "Compose supports amd64 and arm64 only.";; esac
  artifact_name="oneinstack-compose-5.8.1-security1-linux-${host_arch}-r5.tgz"
  artifact_url="https://github.com/oneinstack/Oneinstack-Panel/releases/download/docker-runtime-29.10.1-security1-r5/${artifact_name}"
  case "${host_arch}" in
    amd64) artifact_sha256=87e3cd9eccd7ad96f91cf1edb4c36c08112a76c8e5a11ba7aa6d7253c86d1f3e;;
    arm64) artifact_sha256=f9e03c1889e0c106dc724418b636011e513fbf9084a749b3bc7274ccd59f2d22;;
  esac
}
compose_dependency_roots() { printf '%s\n' ca-certificates curl tar gzip jq; }
required_host_commands() { printf '%s\n' tar gzip sha256sum jq timeout flock; }
install_host_dependencies_online() {
  local -a roots=()
  mapfile -t roots < <(compose_dependency_roots)
  case "${package_manager}" in
    apt) timeout 180 apt-get update -qq; DEBIAN_FRONTEND=noninteractive timeout 600 apt-get -o DPkg::Lock::Timeout=60 install -y --no-install-recommends "${roots[@]}";;
    dnf|yum) timeout 600 "${package_manager}" install -y "${roots[@]}";;
    zypper) timeout 600 zypper --non-interactive install --no-recommends "${roots[@]}";;
  esac
}

validate_offline_bundle() {
  [[ "${ONEINSTACK_OFFLINE_BUNDLE_ID:-}" =~ ^sha256:[0-9a-f]{64}$ && "${ONEINSTACK_OFFLINE_BUNDLE_DIGEST:-}" =~ ^[0-9a-f]{64}$ && "${ONEINSTACK_OFFLINE_BUNDLE_ID}" == "sha256:${ONEINSTACK_OFFLINE_BUNDLE_DIGEST}" ]] || die "OFFLINE_BUNDLE_IDENTITY_MISMATCH: a matching Panel-owned Bundle ID/digest is required."
  [[ "${offline_package_path}" == /* && -d "${offline_package_path}" && ! -L "${offline_package_path}" ]] || die "Offline Bundle path is invalid."
  if find "${offline_package_path}" -type l -print -quit | grep -q .; then die "Offline Bundle symlinks are not accepted."; fi
  local field name digest listed actual package architecture expected="${host_arch}"
  for name in manifest.yaml files.sha256 bundle-info scripts/common.sh scripts/install.sh scripts/verify.sh runtime-binaries.sha256; do
    [[ -f "${offline_package_path}/${name}" ]] || die "OFFLINE_BUNDLE_INCOMPLETE: missing ${name}."
  done
  for field in "component=docker-compose" "packageVersion=${component_version}" "softwareVersion=${software_version}" "osId=${system_id}" "osVersion=${system_version}" "architecture=${host_arch}"; do
    [[ "$(grep -Fxc -- "${field}" "${offline_package_path}/bundle-info")" == 1 ]] || die "OFFLINE_BUNDLE_IDENTITY_MISMATCH: ${field}."
  done
  listed="$(mktemp)"; actual="$(mktemp)"
  while read -r digest name; do
    [[ "${digest}" =~ ^[0-9a-f]{64}$ && "${name}" =~ ^[A-Za-z0-9._+:%~/-]+$ && "${name}" != /* && "/${name}/" != */../* && "/${name}/" != */./* ]] || { rm -f "${listed}" "${actual}"; die "Unsafe Bundle checksum entry."; }
    printf '%s\n' "${name}" >>"${listed}"
  done <"${offline_package_path}/files.sha256"
  sort -o "${listed}" "${listed}"
  (cd "${offline_package_path}" && find . -type f ! -name files.sha256 -print | sed 's#^./##' | sort) >"${actual}"
  cmp -s "${listed}" "${actual}" || { rm -f "${listed}" "${actual}"; die "OFFLINE_BUNDLE_INCOMPLETE: checksum inventory must cover every file exactly once."; }
  rm -f "${listed}" "${actual}"
  (cd "${offline_package_path}" && sha256sum -c files.sha256 --status) || die "OFFLINE_BUNDLE_CHECKSUM_MISMATCH."
  cmp -s "${component_root}/manifest.yaml" "${offline_package_path}/manifest.yaml" || die "Offline manifest does not match the executing component."
  local -a packages=()
  mapfile -t packages < <(find "$(offline_package_dir)" -maxdepth 1 -type f \( -name '*.deb' -o -name '*.rpm' \) -print | sort)
  ((${#packages[@]} > 0)) || die "OFFLINE_DEPENDENCY_MISSING: native packages are required."
  [[ "${host_arch}" != amd64 ]] || expected=x86_64
  [[ "${host_arch}" != arm64 ]] || expected=aarch64
  for package in "${packages[@]}"; do
    if [[ "${package_manager}" == apt ]]; then
      [[ "${package}" == *.deb ]] || die "Offline dependencies must be native DEB files."
      architecture="$(dpkg-deb -f "${package}" Architecture)"
      [[ "${architecture}" == "${host_arch}" || "${architecture}" == all ]] || die "OFFLINE_DEPENDENCY_ARCH_MISMATCH."
    else
      [[ "${package}" == *.rpm ]] || die "Offline dependencies must be native RPM files."
      architecture="$(rpm -qp --qf '%{ARCH}' "${package}" 2>/dev/null)"
      [[ "${architecture}" == "${expected}" || "${architecture}" == noarch ]] || die "OFFLINE_DEPENDENCY_ARCH_MISMATCH."
    fi
  done
  [[ "${package_manager}" != zypper ]] || die "OFFLINE_DEPENDENCY_UNQUALIFIED: SUSE native offline repository/signature qualification is pending; no network fallback."
}

install_host_dependencies_offline() {
  validate_offline_bundle
  case "${package_manager}" in
    apt) install_apt_runtime_dependencies "$(offline_package_dir)";;
    dnf|yum) install_rpm_runtime_dependencies "$(offline_package_dir)";;
    *) die "Unsupported native offline dependency manager.";;
  esac
}

install_apt_runtime_dependencies() (
  set -Eeuo pipefail
  local package_root="$1" local_repo package index=0 package_arch root_lines
  require_command dpkg-deb
  local -a roots=() missing=() packages=()
  root_lines="$(compose_dependency_roots)"
  mapfile -t roots <<<"${root_lines}"
  for package in "${roots[@]}"; do
    [[ "$(dpkg-query -W -f='${Status}' "${package}" 2>/dev/null || true)" == 'install ok installed' ]] || missing+=("${package}")
  done
  ((${#missing[@]} > 0)) || return 0
  local_repo="$(mktemp -d /var/tmp/oneinstack-compose-apt.XXXXXX)"
  trap 'rm -rf -- "${local_repo}"' EXIT
  chmod 0755 -- "${local_repo}"
  install -d -m 0755 -- "${local_repo}/lists/partial" "${local_repo}/archives/partial"
  : >"${local_repo}/Packages"
  mapfile -t packages < <(find "${package_root}" -maxdepth 1 -type f -name '*.deb' -print | sort)
  ((${#packages[@]} > 0)) || die "OFFLINE_DEPENDENCY_MISSING: no native DEB files were bundled."
  for package in "${packages[@]}"; do
    package_arch="$(dpkg-deb -f "${package}" Architecture)"
    [[ "${package_arch}" == "${host_arch}" || "${package_arch}" == all ]] || die "OFFLINE_DEPENDENCY_ARCH_MISMATCH: bundled DEB architecture ${package_arch} is not ${host_arch}."
    index=$((index + 1)); install -m 0644 -- "${package}" "${local_repo}/${index}.deb"
    dpkg-deb --field "${local_repo}/${index}.deb" >>"${local_repo}/Packages"
    printf 'Filename: ./%s.deb\nSize: %s\nSHA256: %s\n\n' "${index}" "$(stat -c '%s' -- "${local_repo}/${index}.deb")" "$(sha256sum "${local_repo}/${index}.deb" | awk '{print $1}')" >>"${local_repo}/Packages"
  done
  # Hash-verified Bundle files are the only repository. Request missing runtime
  # roots, keeping already-satisfied system packages and administrator sources.
  printf 'deb [trusted=yes] file:%s ./\n' "${local_repo}" >"${local_repo}/sources.list"
  local -a options=(-o "Dir::Etc::sourcelist=${local_repo}/sources.list" -o Dir::Etc::sourceparts=- -o "Dir::State::lists=${local_repo}/lists" -o "Dir::Cache::archives=${local_repo}/archives" -o Acquire::Languages=none -o APT::Get::List-Cleanup=false)
  apt-get "${options[@]}" update
  DEBIAN_FRONTEND=noninteractive apt-get "${options[@]}" install -y --no-install-recommends --no-remove "${missing[@]}"
)

install_rpm_runtime_dependencies() (
  set -Eeuo pipefail
  local package_root="$1" package local_repo
  local -a roots=() missing=()
  mapfile -t roots < <(compose_dependency_roots)
  for package in "${roots[@]}"; do
    rpm -q "${package}" >/dev/null 2>&1 || missing+=("${package}")
  done
  ((${#missing[@]} > 0)) || return 0
  [[ -f "${package_root}/repodata/repomd.xml" ]] || die "OFFLINE_DEPENDENCY_MISSING: rebuild the Docker Compose Bundle with native RPM repository metadata."
  local_repo="$(mktemp -d /var/tmp/oneinstack-compose-rpm.XXXXXX)"
  trap 'rm -rf -- "${local_repo}"' EXIT
  install -d -m 0750 -- "${local_repo}/repos" "${local_repo}/cache" "${local_repo}/persist"
  cat >"${local_repo}/repos/tengine.repo" <<EOF
[oneinstack-compose-local]
name=Checked Docker Compose offline dependencies
baseurl=file://${package_root}
enabled=1
gpgcheck=1
metadata_expire=-1
EOF
  # Only missing roots become requests. Installed system packages may satisfy
  # dependencies; do not force every closure RPM into a system-wide upgrade.
  "${package_manager}" --noplugins --disablerepo='*' --enablerepo=oneinstack-compose-local \
    --setopt="reposdir=${local_repo}/repos" --setopt="cachedir=${local_repo}/cache" \
    --setopt="persistdir=${local_repo}/persist" --setopt=install_weak_deps=False \
    install -y "${missing[@]}" || die "OFFLINE_DEPENDENCY_MISSING: local Docker Compose runtime roots or trusted native RPM signing keys are missing."
)

resolve_artifact() {
  local actual cached="/var/cache/oneinstack/docker-compose/5.8.1-security1-r5/${artifact_name}"
  if [[ "${install_mode}" == offline ]]; then
    validate_offline_bundle
    artifact_path="${offline_package_path}/artifacts/${host_arch}/${artifact_name}"
  elif [[ -f "${component_root}/artifacts/${host_arch}/${artifact_name}" ]]; then
    artifact_path="${component_root}/artifacts/${host_arch}/${artifact_name}"
  elif [[ -f "${cached}" ]]; then
    artifact_path="${cached}"
  else
    require_command curl
    artifact_temp_path="$(mktemp --tmpdir oneinstack-compose.XXXXXX.tgz)"
    download_artifact "${artifact_temp_path}" || { local status="$?"; cleanup_artifact; return "${status}"; }
    artifact_path="${artifact_temp_path}"
  fi
  [[ -f "${artifact_path}" && ! -L "${artifact_path}" ]] || die "Pinned Docker Compose runtime artifact is missing or a symlink."
  actual="$(artifact_checksum "${artifact_path}")"
  [[ "${actual}" == "${artifact_sha256}" ]] || die "COMPOSE_ARTIFACT_CHECKSUM_MISMATCH: pinned security SDK differs."
}

docker_local() (
  local config
  config="$(mktemp -d)"
  trap 'rm -rf -- "${config}"' EXIT
  env -u DOCKER_HOST -u DOCKER_CONTEXT -u DOCKER_TLS -u DOCKER_TLS_VERIFY -u DOCKER_CERT_PATH -u DOCKER_API_VERSION -u DOCKER_CONFIG \
    timeout 30 /usr/local/bin/docker --config "${config}" --host unix:///run/docker.sock "$@"
)
check_engine() {
  require_command jq; require_command timeout; require_command sha256sum
  local binary expected actual version features
  for binary in docker dockerd containerd containerd-shim-runc-v2 ctr runc docker-init docker-proxy; do
    [[ -L "/usr/local/bin/${binary}" && "$(readlink "/usr/local/bin/${binary}")" == "${engine_bin}/${binary}" ]] || die "COMPOSE_ENGINE_SECURITY_BUILD_REQUIRED: activate the qualified local Docker security SDK first."
    expected="$(awk -v a="${host_arch}" -v b="engine/${binary}" '$1==a && $2==b {print $3}' "${component_root}/runtime-binaries.sha256")"
    actual="$(artifact_checksum "${engine_bin}/${binary}")"
    [[ "${expected}" =~ ^[0-9a-f]{64}$ && "${actual}" == "${expected}" ]] || die "COMPOSE_ENGINE_SECURITY_BUILD_REQUIRED: ${binary} differs from the qualified SDK."
  done
  version="$(docker_local version --format '{{json .Server}}')" || die "COMPOSE_ENGINE_UNAVAILABLE: start the local qualified Docker Engine."
  jq -e '.Version=="29.10.1" and .GitCommit=="54cd494+oneinstack.security1" and .GoVersion=="go1.27.4" and any(.Components[]; .Name=="containerd" and .Version=="v2.4.3") and any(.Components[]; .Name=="runc" and .Version=="1.6.0+oneinstack.security1")' <<<"${version}" >/dev/null || die "COMPOSE_ENGINE_SECURITY_BUILD_REQUIRED: live daemon security identity differs."
  features="$(docker_local info --format '{{json .Runtimes.runc}}')" || die "Local OCI runtime features are unavailable."
  jq -e '.status["org.opencontainers.runtime-spec.features"] | fromjson | .annotations | .["io.github.seccomp.libseccomp.version"]=="2.6.2" and .["com.cyphar.pathrs.libpathrs.version"]=="0.2.7" and .["org.opencontainers.runc.version"]=="1.6.0+oneinstack.security1"' <<<"${features}" >/dev/null || die "COMPOSE_ENGINE_SECURITY_BUILD_REQUIRED: live runc static dependencies differ."
}
check_existing_installation() {
  local version target
  [[ ! -L "${state_dir}/installed.json" && ! -L "${managed_root}" && ! -L "${plugin_dir}" ]] || die "Compose managed paths cannot be symlinks."
  if [[ -f "${state_dir}/installed.json" ]]; then
    jq -e '.component=="docker-compose" and .ownership=="managed"' "${state_dir}/installed.json" >/dev/null || die "COMPOSE_OWNERSHIP_UNKNOWN: managed state is invalid."
    version="$(jq -r '.softwareVersion' "${state_dir}/installed.json")"
    [[ "${version}" == 5.5.1 || "${version}" == 5.8.1 ]] || die "COMPOSE_MIGRATION_UNQUALIFIED: qualify this source release before migration."
    target="$(readlink "${plugin_path}" || true)"
    case "${target}" in "${managed_root}/5.5.1/docker-compose"|"${version_root}/docker-compose") ;; *) die "COMPOSE_OWNERSHIP_UNKNOWN: managed plugin link changed.";; esac
    [[ -x "${target}" && ! -L "${target}" ]] || die "Recorded managed plugin is unavailable."
    [[ "$("${target}" version --short)" == "${version}" ]] || die "Managed plugin and recorded version differ."
  else
    [[ ! -e "${plugin_path}" && ! -L "${plugin_path}" ]] || die "COMPOSE_EXTERNAL_PLUGIN: review the existing plugin before adoption."
  fi
}
validate_plugin_binary() {
  local root="$1" expected
  expected="$(awk -v a="${host_arch}" '$1==a && $2=="docker-compose" {print $3}' "${component_root}/runtime-binaries.sha256")"
  [[ -f "${root}/docker-compose" && ! -L "${root}/docker-compose" && -x "${root}/docker-compose" && "${expected}" =~ ^[0-9a-f]{64}$ && "$(artifact_checksum "${root}/docker-compose")" == "${expected}" ]] || die "COMPOSE_SECURITY_BUILD_REQUIRED: plugin hash differs."
  [[ "$("${root}/docker-compose" version --short)" == "${software_version}" ]] || die "Unexpected Compose runtime version."
}
prepare_candidate() {
  install -d -m 0755 "${managed_root}"
  [[ ! -L "${managed_root}" && ! -L "${version_root}" ]] || die "Compose runtime directory cannot be a symlink."
  if [[ -e "${version_root}" ]]; then validate_plugin_binary "${version_root}"; return; fi
  candidate_root="$(mktemp -d "${managed_root}/.candidate.XXXXXX")"
  tar -xzf "${artifact_path}" -C "${candidate_root}" docker-compose runtime-build.json
  jq -e --arg arch "${host_arch}" '.kind=="compose" and .revision=="r5" and .architecture==$arch and .versions.compose=="5.8.1" and .tools.go=="1.27.4"' "${candidate_root}/runtime-build.json" >/dev/null || die "COMPOSE_SDK_IDENTITY_MISMATCH."
  validate_plugin_binary "${candidate_root}"
  mv -T -- "${candidate_root}" "${version_root}"
  candidate_root=""
  chmod 0755 "${version_root}"
}
snapshot_existing() {
  validate_task_id
  [[ "$(cat "${pending_file}")" == "${ONEINSTACK_TASK_ID}" ]] || die "COMPOSE_RECOVERY_OWNERSHIP_MISMATCH."
  install -d -m 0700 "${migration_dir}"
  printf '1\n' >"${migration_dir}/transaction-version"
  printf '%s\n' "${ONEINSTACK_TASK_ID}" >"${migration_dir}/task-id"
  [[ ! -e "${plugin_path}" && ! -L "${plugin_path}" ]] || cp -a "${plugin_path}" "${migration_dir}/previous-plugin"
  [[ ! -f "${state_dir}/installed.json" ]] || cp -a "${state_dir}/installed.json" "${migration_dir}/previous-state.json"
  : >"${migration_dir}/metadata-ready"
}
atomic_plugin_link() {
  local target="$1" temp
  install -d -m 0755 "${plugin_dir}"
  temp="$(mktemp -d "${plugin_dir}/.oneinstack-compose.XXXXXX")"
  ln -s -- "${target}" "${temp}/docker-compose" || { rmdir "${temp}"; return 1; }
  mv -Tf -- "${temp}/docker-compose" "${plugin_path}" || { rm -f "${temp}/docker-compose"; rmdir "${temp}"; return 1; }
  rmdir "${temp}" || return 1
}
write_state() {
  local temp
  temp="$(mktemp "${state_dir}/.installed.XXXXXX")"
  printf '{"component":"docker-compose","componentVersion":"%s","softwareVersion":"%s","runtimeVersion":"%s","ownership":"managed","pluginPath":"%s","installMode":"%s","artifactSHA256":"%s"}\n' \
    "${component_version}" "${software_version}" "${software_version}" "${plugin_path}" "${install_mode}" "${artifact_sha256}" >"${temp}"
  chmod 0640 "${temp}"
  # Pre-record the owned new bytes so interruption after atomic rename is recoverable.
  artifact_checksum "${temp}" >"${migration_dir}/new-state-sha256"
  mv -Tf -- "${temp}" "${state_dir}/installed.json"
}
verify_runtime() {
  check_engine
  [[ -L "${plugin_path}" && "$(readlink "${plugin_path}")" == "${version_root}/docker-compose" ]] || die "COMPOSE_OWNERSHIP_UNKNOWN: active plugin differs."
  validate_plugin_binary "${version_root}"
  [[ "$(docker_local compose version --short)" == "${software_version}" ]] || die "Docker CLI plugin resolution differs from the managed Compose runtime."
}
clear_owned_recovery() {
  [[ ! -e "${pending_file}" ]] || { [[ "$(cat "${pending_file}")" == "${ONEINSTACK_TASK_ID}" ]] || die "COMPOSE_RECOVERY_OWNERSHIP_MISMATCH."; rm -f "${pending_file}"; }
  [[ ! -d "${migration_dir}" ]] || rm -rf -- "${migration_dir}"
}
restore_previous() {
  validate_task_id
  [[ ! -L "${pending_file}" && ! -L "${state_dir}/installed.json" ]] || die "Recovery reservation/state cannot be symlinks."
  [[ -f "${pending_file}" && "$(cat "${pending_file}")" == "${ONEINSTACK_TASK_ID}" ]] || die "COMPOSE_RECOVERY_OWNERSHIP_MISMATCH."
  if [[ ! -d "${migration_dir}" ]]; then clear_owned_recovery; return; fi
  validate_recovery_owner "${migration_dir}"
  if [[ ! -f "${migration_dir}/metadata-ready" ]]; then clear_owned_recovery; return; fi
  if [[ -f "${migration_dir}/mutations-started" ]]; then
    local target previous_target="" current previous="" new=""
    [[ ! -L "${migration_dir}/previous-plugin" ]] || previous_target="$(readlink "${migration_dir}/previous-plugin")"
    target="$(readlink "${plugin_path}" || true)"
    [[ "${target}" == "${version_root}/docker-compose" || "${target}" == "${previous_target}" ]] || die "COMPOSE_RECOVERY_REFUSED: active plugin changed outside this task; point preserved."
    if [[ -f "${state_dir}/installed.json" ]]; then
      current="$(artifact_checksum "${state_dir}/installed.json")"
      [[ ! -f "${migration_dir}/previous-state.json" ]] || previous="$(artifact_checksum "${migration_dir}/previous-state.json")"
      [[ ! -f "${migration_dir}/new-state-sha256" ]] || new="$(cat "${migration_dir}/new-state-sha256")"
      [[ "${current}" == "${previous}" || "${current}" == "${new}" ]] || die "COMPOSE_RECOVERY_REFUSED: state changed outside this task; point preserved."
    fi
    if [[ -L "${migration_dir}/previous-plugin" ]]; then atomic_plugin_link "$(readlink "${migration_dir}/previous-plugin")" || return 1; else rm -f -- "${plugin_path}" || return 1; fi
    if [[ -f "${migration_dir}/previous-state.json" ]]; then cp -a "${migration_dir}/previous-state.json" "${state_dir}/installed.json" || return 1; else rm -f "${state_dir}/installed.json" || return 1; fi
  fi
  clear_owned_recovery
}
