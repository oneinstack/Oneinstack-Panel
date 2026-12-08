#!/usr/bin/env bash
set -Eeuo pipefail
umask 027

component_id="docker"
software_version="${SOFTWARE_VERSION:-29.10.1}"
component_version="1.0.26"
service_name="docker"
state_root="${ONEINSTACK_COMPONENT_STATE:-/var/lib/oneinstack/components}"
state_dir="${state_root}/${component_id}"
migration_dir="${state_dir}/migration"
component_root="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.." && pwd)"
docker_config_dir="/etc/docker"
managed_root="/usr/local/lib/oneinstack/docker"
version_root="${managed_root}/${software_version}-oneinstack-security1-r5"
version_bin_dir="${version_root}/bin"
docker_socket="/run/docker.sock"
containerd_socket="/run/containerd/containerd.sock"

host_arch=""
system_id=""
system_version=""
package_manager=""
install_mode="${ONEINSTACK_INSTALL_MODE:-center}"
offline_package_path="${ONEINSTACK_OFFLINE_PACKAGE_PATH:-}"
artifact_name="docker-29.10.1.tgz"
artifact_sha256=""
artifact_url=""
artifact_path=""
artifact_temp_path=""

pending_file="${state_dir}/install-pending"
candidate_root=""
install_transaction_owned=false
previous_bin_dir=""
previous_state_file=""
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


check_kernel_and_cgroups() {
  local kernel_major kernel_minor
  kernel_major="$(uname -r | cut -d. -f1)"
  kernel_minor="$(uname -r | cut -d. -f2)"
  [[ "${kernel_major}" =~ ^[0-9]+$ && "${kernel_minor}" =~ ^[0-9]+$ ]] || die "Cannot determine Linux kernel version."
  (( kernel_major > 3 || (kernel_major == 3 && kernel_minor >= 10) )) ||
    die "Linux kernel ${kernel_major}.${kernel_minor} is older than the required 3.10."
  [[ -d /sys/fs/cgroup ]] || die "The cgroup hierarchy is unavailable."
  [[ -e /sys/fs/cgroup/cgroup.controllers || -d /sys/fs/cgroup/systemd || -d /sys/fs/cgroup/cpu ]] ||
    die "The cgroup hierarchy is not mounted in a usable form."
}


check_systemd_base() {
  require_command systemctl
  [[ -d /run/systemd/system ]] || die "systemd is not the active init system."
}


check_host_prerequisites() {
  check_kernel_and_cgroups
  check_systemd_base
}


systemd_property() {
  local unit="$1" property="$2" value
  value="$(systemctl show "${unit}" --property="${property}" 2>/dev/null |
    sed -n "s/^${property}=//p")"
  printf '%s' "${value}"
}


stop_and_disable_unit() {
  local unit="$1"
  if ! systemctl stop "${unit}" 2>/dev/null; then
    if systemctl is-active --quiet "${unit}" 2>/dev/null; then
      return 1
    fi
  fi
  if ! systemctl disable "${unit}" 2>/dev/null; then
    if systemctl is-enabled --quiet "${unit}" 2>/dev/null; then
      return 1
    fi
  fi
  return 0
}


stop_unit() {
  local unit="$1"
  if systemctl stop "${unit}" 2>/dev/null; then
    return 0
  fi
  systemctl is-active --quiet "${unit}" 2>/dev/null && return 1
  return 0
}


ensure_service_started() {
  local unit="$1" label="$2" result exit_status
  if systemctl restart "${unit}" 2>/dev/null || systemctl start "${unit}" 2>/dev/null; then
    return 0
  fi
  result="$(systemd_property "${unit}" Result)"
  exit_status="$(systemd_property "${unit}" ExecMainStatus)"
  die "${label} failed to start (systemd result=${result:-unknown}, exit-status=${exit_status:-unknown}); inspect journalctl -u ${unit}."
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
      "Docker Engine artifact download failed (curl ${status}); retrying after attempt ${attempt}/3"
    sleep "${attempt}"
  done
  emit_progress 35 artifact.download.failed "Docker Engine artifact download failed (curl ${status})"
  printf 'ERROR: ARTIFACT_DOWNLOAD_FAILED: Docker Engine %s download from the pinned project SDK source failed after %s/3 attempts (curl %s, HTTP %s). Check host DNS, HTTPS connectivity and proxy settings, or use a verified offline Bundle.\n' \
    "${software_version}" "${attempt}" "${status}" "${http_status:-000}" >&2
  return "${status}"
}


cleanup_artifact() {
  [[ -z "${artifact_temp_path}" ]] || rm -f -- "${artifact_temp_path}"
  artifact_temp_path=""
}


snapshot_path() {
  local root="$1" key="$2" source="$3"
  install -d -m 0700 -- "${root}/paths" "${root}/present"
  if [[ -e "${source}" || -L "${source}" ]]; then
    cp -a -- "${source}" "${root}/paths/${key}"
    : >"${root}/present/${key}"
  fi
}


remove_managed_links() {
  local binary target
  for binary in docker dockerd containerd containerd-shim-runc-v2 ctr runc docker-init docker-proxy; do
    target="/usr/local/bin/${binary}"
    if [[ -L "${target}" && "$(readlink -- "${target}")" == "${managed_root}"/* ]]; then
      rm -f -- "${target}"
    fi
  done
}


write_unit_files() {
  install -d -m 0755 -- /etc/systemd/system
  cat >"/etc/systemd/system/containerd.service" <<UNIT
[Unit]
Description=containerd container runtime
Documentation=https://containerd.io
After=network.target local-fs.target
Before=docker.service

[Service]
Type=notify
ExecStart=${version_bin_dir}/containerd
Restart=always
RestartSec=2
LimitNOFILE=infinity
LimitNPROC=infinity
LimitCORE=infinity
TasksMax=infinity
Delegate=yes
KillMode=process

[Install]
WantedBy=multi-user.target
UNIT
  chmod 0644 /etc/systemd/system/containerd.service
  cat >"/etc/systemd/system/docker.socket" <<'UNIT'
[Unit]
Description=Docker Socket for the API

[Socket]
ListenStream=/run/docker.sock
SocketMode=0660
SocketUser=root
SocketGroup=docker

[Install]
WantedBy=sockets.target
UNIT
  cat >"/etc/systemd/system/docker.service" <<UNIT
[Unit]
Description=Docker Application Container Engine
Documentation=https://docs.docker.com
After=network-online.target docker.socket containerd.service
Wants=network-online.target
Requires=docker.socket containerd.service

[Service]
Type=notify
ExecStart=${version_bin_dir}/dockerd --host=fd:// --containerd=${containerd_socket} --group=docker
ExecReload=/bin/kill -s HUP \$MAINPID
TimeoutStartSec=0
Restart=on-failure
RestartSec=2
LimitNOFILE=infinity
LimitNPROC=infinity
LimitCORE=infinity
TasksMax=infinity
Delegate=yes
KillMode=process

[Install]
WantedBy=multi-user.target
UNIT
  chmod 0644 /etc/systemd/system/docker.service /etc/systemd/system/docker.socket
}


docker_local() {
  local binary="/usr/local/bin/docker"
  [[ -x "${binary}" ]] || return 1
  env -u DOCKER_HOST -u DOCKER_CONTEXT -u DOCKER_TLS -u DOCKER_TLS_VERIFY -u DOCKER_CERT_PATH -u DOCKER_API_VERSION \
    timeout 20 "${binary}" --host "unix://${docker_socket}" "$@"
}

docker_version() { docker_local version --format '{{.Server.Version}}' 2>/dev/null; }

docker_client_version() { docker_local version --format '{{.Client.Version}}' 2>/dev/null; }

docker_version_pair() { docker_local version --format '{{.Client.Version}}|{{.Server.Version}}' 2>/dev/null; }

validate_task_id() {
  [[ "${ONEINSTACK_TASK_ID:-}" =~ ^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$ ]] || die "DOCKER_TASK_ID_REQUIRED: use the original Panel task identity for installation, verification and recovery."
}

validate_inputs() {
  [[ "${software_version}" == "29.10.1" ]] || die "DOCKER_SECURITY_UPDATE_REQUIRED: select the pinned Docker29.10.1 security SDK."
  [[ "${install_mode}" == center || "${install_mode}" == offline ]] || die "ONEINSTACK_INSTALL_MODE must be center or offline."
  [[ "${state_root}" == /* && "$(realpath -m -- "${state_root}")" == "${state_root}" && ! -L "${state_root}" && ! -L "${state_dir}" ]] || die "Component state must be a normalized absolute directory, not a symlink."
  case "${state_root}" in /|/var|/var/lib|/var/lib/oneinstack|/etc|/etc/*|/usr|/usr/*|/run|/run/*|/bin|/bin/*|/sbin|/sbin/*|/lib|/lib/*|/lib64|/lib64/*|/proc|/proc/*|/sys|/sys/*|/dev|/dev/*|/boot|/boot/*|/var/lib/docker|/var/lib/docker/*|/var/lib/containerd|/var/lib/containerd/*) die "Component state cannot overlap system paths or Docker/containerd data.";; esac
}

map_host_arch() {
  case "$(uname -m)" in x86_64) host_arch=amd64;; aarch64|arm64) host_arch=arm64;; *) die "Docker supports amd64 and arm64 only.";; esac
  artifact_name="oneinstack-docker-29.10.1-security1-linux-${host_arch}-r5.tgz"
  artifact_url="https://github.com/oneinstack/Oneinstack-Panel/releases/download/docker-runtime-29.10.1-security1-r5/${artifact_name}"
  case "${host_arch}" in
    amd64) artifact_sha256=83f236bb6577860040038a283cadbbf823326eeb94a547f4aac290c22bda63ec;;
    arm64) artifact_sha256=7d4d4eab533eaaaf37990420d6c3ddd457fe477a430c8ef3aca8182f24bca28d;;
  esac
}

check_systemd_and_networking() {
  check_systemd_base
  require_command iptables; require_command ip6tables
  iptables --version >/dev/null 2>&1 || die "iptables is unavailable."
  ip6tables --version >/dev/null 2>&1 || die "ip6tables is unavailable."
  [[ ! -e "${docker_socket}" || -S "${docker_socket}" ]] || die "Docker API socket path is occupied by a regular file."
  if [[ -r /sys/module/apparmor/parameters/enabled ]] && grep -q '^Y' /sys/module/apparmor/parameters/enabled; then
    require_command apparmor_parser
  fi
  # Never create/chmod/chown an existing Docker data root or disable SELinux/AppArmor.
}

required_host_commands() { printf '%s\n' tar gzip sha256sum systemctl iptables ip6tables jq timeout; }

docker_dependency_roots() {
  case "${package_manager}" in
    apt) printf '%s\n' ca-certificates curl tar gzip iptables iproute2 procps jq
      if [[ -r /sys/module/apparmor/parameters/enabled ]] && grep -q '^Y' /sys/module/apparmor/parameters/enabled; then printf 'apparmor\n'; fi;;
    dnf|yum)
      local curl_package=curl
      rpm -q curl-minimal >/dev/null 2>&1 && curl_package=curl-minimal
      printf '%s\n' ca-certificates "${curl_package}" tar gzip iptables iproute procps-ng jq;;
    zypper) printf '%s\n' ca-certificates curl tar gzip iptables iproute2 procps jq
      if [[ -r /sys/module/apparmor/parameters/enabled ]] && grep -q '^Y' /sys/module/apparmor/parameters/enabled; then printf 'apparmor-parser\n'; fi;;
  esac
}

install_host_dependencies_online() {
  local -a roots=()
  mapfile -t roots < <(docker_dependency_roots)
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
  for field in "component=docker" "packageVersion=${component_version}" "softwareVersion=${software_version}" "osId=${system_id}" "osVersion=${system_version}" "architecture=${host_arch}"; do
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

resolve_artifact() {
  local actual cached="/var/cache/oneinstack/docker/29.10.1-security1-r5/${artifact_name}"
  if [[ "${install_mode}" == offline ]]; then
    validate_offline_bundle
    artifact_path="${offline_package_path}/artifacts/${host_arch}/${artifact_name}"
  elif [[ -f "${component_root}/artifacts/${host_arch}/${artifact_name}" ]]; then
    artifact_path="${component_root}/artifacts/${host_arch}/${artifact_name}"
  elif [[ -f "${cached}" ]]; then
    artifact_path="${cached}"
  else
    require_command curl
    artifact_temp_path="$(mktemp --tmpdir oneinstack-docker.XXXXXX.tgz)"
    download_artifact "${artifact_temp_path}" || { local status="$?"; cleanup_artifact; return "${status}"; }
    artifact_path="${artifact_temp_path}"
  fi
  [[ -f "${artifact_path}" && ! -L "${artifact_path}" ]] || die "Pinned Docker runtime artifact is missing or a symlink."
  actual="$(artifact_checksum "${artifact_path}")"
  [[ "${actual}" == "${artifact_sha256}" ]] || die "DOCKER_ARTIFACT_CHECKSUM_MISMATCH: pinned security SDK differs."
}

validate_security_binaries() {
  local root="$1" binary expected actual output
  for binary in docker dockerd containerd containerd-shim-runc-v2 ctr runc docker-init docker-proxy; do
    [[ -f "${root}/${binary}" && ! -L "${root}/${binary}" && -x "${root}/${binary}" ]] || die "DOCKER_SDK_INCOMPLETE: ${binary}."
    expected="$(awk -v a="${host_arch}" -v b="${binary}" '$1==a && $2==b {print $3}' "${component_root}/runtime-binaries.sha256")"
    [[ "${expected}" =~ ^[0-9a-f]{64}$ ]] || die "DOCKER_SDK_IDENTITY_MISSING."
    actual="$(artifact_checksum "${root}/${binary}")"
    [[ "${actual}" == "${expected}" ]] || die "DOCKER_SECURITY_BUILD_REQUIRED: ${binary} does not match the fixed SDK."
  done
  output="$("${root}/dockerd" --version)"; [[ "${output}" == *'29.10.1'*'oneinstack.security1'* ]] || die "Docker Engine security identity mismatch."
  output="$("${root}/containerd" --version)"; [[ "${output}" == *'v2.4.3'*'oneinstack.security1'* ]] || die "containerd security identity mismatch."
  output="$("${root}/runc" --version)"; [[ "${output}" == *'1.6.0+oneinstack.security1'* && "${output}" == *'libseccomp: 2.6.2'* && "${output}" == *'libpathrs: 0.2.7'* ]] || die "runc static security dependency mismatch."
}

validate_daemon_configuration() {
  [[ ! -f "${docker_config_dir}/daemon.json" ]] || {
    PATH="${version_bin_dir}:${PATH}" "${version_bin_dir}/dockerd" --validate --config-file "${docker_config_dir}/daemon.json" >/dev/null || die "DOCKER_CONFIG_INVALID: current daemon configuration must validate before activation."
    local runtime_path
    runtime_path="$(jq -r '.runtimes.runc.path // "runc"' "${docker_config_dir}/daemon.json")"
    case "${runtime_path}" in runc|/usr/local/bin/runc|"${version_bin_dir}/runc") ;; *) die "DOCKER_RUNTIME_UNQUALIFIED: custom runc executable would bypass the pinned security SDK; update it explicitly before upgrade.";; esac
  }
}
prepare_candidate() {
  [[ -d "${managed_root}" ]] || install -d -m 0755 "${managed_root}"
  [[ ! -L "${managed_root}" && ! -L "${version_root}" ]] || die "Docker runtime path is a symlink."
  if [[ -e "${version_root}" ]]; then validate_security_binaries "${version_bin_dir}"; return 0; fi
  candidate_root="$(mktemp -d "${managed_root}/.candidate.XXXXXX")"
  install -d -m 0755 "${candidate_root}/bin"
  local binary
  for binary in docker dockerd containerd containerd-shim-runc-v2 ctr runc docker-init docker-proxy; do
    tar -xzf "${artifact_path}" --strip-components=1 -C "${candidate_root}/bin" "docker/${binary}"
  done
  tar -xOf "${artifact_path}" runtime-build.json >"${candidate_root}/runtime-build.json"
  jq -e --arg arch "${host_arch}" '.kind=="engine" and .revision=="r5" and .architecture==$arch and .versions.engine=="29.10.1" and .versions.containerd=="2.4.3" and .versions.libseccomp=="2.6.2"' "${candidate_root}/runtime-build.json" >/dev/null || die "DOCKER_SDK_IDENTITY_MISMATCH."
  validate_security_binaries "${candidate_root}/bin"
  # Cache directories are immutable. Activation updates links, never a live binary.
  mv -T -- "${candidate_root}" "${version_root}"
  candidate_root=""
  chmod 0755 "${version_root}"
}

require_no_pending_transaction() {
  [[ ! -e "${pending_file}" && ! -L "${pending_file}" && ! -e "${migration_dir}" && ! -L "${migration_dir}" ]] || die "DOCKER_RECOVERY_PENDING: verify or restore the original unfinished task before another install or uninstall."
}

begin_install_transaction() {
  validate_task_id
  require_no_pending_transaction
  install -d -m 0700 "${state_dir}"
  (umask 077; set -o noclobber; printf '%s\n' "${ONEINSTACK_TASK_ID}" >"${pending_file}") || die "DOCKER_RECOVERY_PENDING: transaction reservation exists."
  install_transaction_owned=true
}

validate_recovery_owner() {
  local root="$1" owner=""
  [[ ! -L "${root}" && -f "${root}/transaction-version" && -f "${root}/task-id" ]] || die "DOCKER_LEGACY_RECOVERY_REQUIRED: use the original pinned task for legacy recovery metadata."
  IFS= read -r owner <"${root}/task-id"
  [[ "${owner}" == "${ONEINSTACK_TASK_ID:-}" && -n "${owner}" ]] || die "DOCKER_RECOVERY_OWNERSHIP_MISMATCH: recovery point belongs to another task."
}

check_existing_installation() {
  local binary target state_file="${state_dir}/installed.json" active=false version policy="${1:-installation}"
  previous_bin_dir=""; previous_state_file=""
  [[ ! -L "${state_file}" ]] || die "Managed Docker state cannot be a symlink."
  if [[ -f "${state_file}" ]]; then
    jq -e '.component=="docker" and .ownership=="managed" and (.softwareVersion|type=="string")' "${state_file}" >/dev/null || die "DOCKER_OWNERSHIP_UNKNOWN: installed state is not managed Docker."
    version="$(jq -r '.softwareVersion' "${state_file}")"
    [[ "${version}" == 29.8.0 || "${version}" == 29.10.1 ]] || die "DOCKER_MIGRATION_UNQUALIFIED: qualify this source release separately; this SDK accepts managed29.8.0 or29.10.1 only, without cross-major migration."
    [[ "$(printf '%s\n' "${version}" "${software_version}" | sort -V | head -n1)" == "${version}" ]] || die "DOCKER_DOWNGRADE_UNSUPPORTED: preserve the newer runtime and its data."
    target="$(readlink /usr/local/bin/dockerd || true)"
    [[ "${target}" == "${managed_root}/"*/bin/dockerd && "${target#"${managed_root}/"}" != */../* && -x "${target}" ]] || die "DOCKER_OWNERSHIP_UNKNOWN: managed daemon link changed."
    previous_bin_dir="${target%/dockerd}"; previous_state_file="${state_file}"
    [[ "${previous_bin_dir#"${managed_root}/"}" =~ ^[A-Za-z0-9._-]+/bin$ ]] || die "Managed runtime path is unsafe."
    for binary in docker dockerd containerd containerd-shim-runc-v2 ctr runc docker-init docker-proxy; do
      [[ -L "/usr/local/bin/${binary}" && "$(readlink "/usr/local/bin/${binary}")" == "${previous_bin_dir}/${binary}" ]] || die "DOCKER_OWNERSHIP_UNKNOWN: managed ${binary} link changed."
    done
    for binary in docker.service containerd.service; do
      [[ "$(systemd_property "${binary}" FragmentPath)" == "/etc/systemd/system/${binary}" ]] || die "DOCKER_OWNERSHIP_UNKNOWN: managed unit changed."
      grep -Fq "${previous_bin_dir}/" "/etc/systemd/system/${binary}" || die "Managed unit no longer uses the recorded Docker SDK."
    done
    if [[ "${policy}" != maintenance ]] && systemctl is-active --quiet docker.service; then
      [[ "$(docker_version)" == "${version}" ]] || die "DOCKER_VERSION_UNKNOWN: live daemon and managed state differ."
      [[ "$(docker_local info --format '{{.DefaultRuntime}}')" == runc ]] || die "DOCKER_RUNTIME_UNQUALIFIED: custom default OCI runtime must be reviewed separately."
      if [[ "$(docker_local info --format '{{.LiveRestoreEnabled}}|{{.ContainersRunning}}')" =~ ^true\|[1-9] ]]; then die "DOCKER_LIVE_RESTORE_UNQUALIFIED: stop the running containers or use a separately reviewed live-restore upgrade procedure."; fi
    fi
  elif [[ -f "${state_dir}/preserved/installed.json" ]]; then
    jq -e '.component=="docker" and .ownership=="managed"' "${state_dir}/preserved/installed.json" >/dev/null || die "Preserved Docker ownership metadata is invalid."
    previous_state_file="${state_dir}/preserved/installed.json"
    previous_bin_dir="$(jq -r '.runtimeBin // empty' "${previous_state_file}")"
    [[ "${previous_bin_dir#"${managed_root}/"}" =~ ^[A-Za-z0-9._-]+/bin$ && "${previous_bin_dir}" == "${managed_root}/"* ]] || die "Preserved Docker SDK path is invalid."
    for binary in docker.service docker.socket containerd.service; do
      systemctl is-active --quiet "${binary}" && die "DOCKER_EXTERNAL_INSTALLATION: an external service is active after managed removal."
    done
    for binary in docker dockerd containerd containerd-shim-runc-v2 ctr runc docker-init docker-proxy; do
      [[ ! -e "/usr/local/bin/${binary}" && ! -L "/usr/local/bin/${binary}" ]] || die "DOCKER_EXTERNAL_INSTALLATION: a local binary appeared after removal."
    done
  else
    local existing_path
    for existing_path in /etc/docker /etc/containerd /var/lib/docker /var/lib/containerd; do
      if [[ -e "${existing_path}" ]] && { [[ ! -d "${existing_path}" ]] || find "${existing_path}" -mindepth 1 -maxdepth 1 -print -quit | grep -q .; }; then
        die "DOCKER_EXTERNAL_DATA_UNCLAIMED: existing Docker/containerd config or data has no managed ownership record; review/migrate it explicitly without deleting user data."
      fi
    done
    for binary in docker dockerd containerd containerd-shim-runc-v2 ctr runc docker-init docker-proxy; do
      ! command -v "${binary}" >/dev/null 2>&1 || die "DOCKER_EXTERNAL_INSTALLATION: manage the existing runtime or migrate it explicitly."
      [[ ! -e "/usr/local/bin/${binary}" && ! -L "/usr/local/bin/${binary}" ]] || die "DOCKER_EXTERNAL_INSTALLATION: local binary path is occupied."
    done
    for binary in docker.service docker.socket containerd.service; do
      [[ "$(systemd_property "${binary}" LoadState)" == not-found ]] || die "DOCKER_EXTERNAL_INSTALLATION: existing runtime unit requires explicit migration."
    done
  fi
}

snapshot_existing() {
  local owner unit binary
  IFS= read -r owner <"${pending_file}"
  [[ "${owner}" == "${ONEINSTACK_TASK_ID}" ]] || die "DOCKER_RECOVERY_OWNERSHIP_MISMATCH."
  mkdir -m 0700 "${migration_dir}"
  printf '%s\n' "${ONEINSTACK_TASK_ID}" >"${migration_dir}/task-id"
  printf '1\n' >"${migration_dir}/transaction-version"
  printf '%s\n' "${previous_bin_dir}" >"${migration_dir}/previous-bin"
  for unit in docker.service docker.socket containerd.service; do
    systemctl is-active --quiet "${unit}" && : >"${migration_dir}/${unit}.active"
    systemctl is-enabled --quiet "${unit}" && : >"${migration_dir}/${unit}.enabled"
    snapshot_path "${migration_dir}" "${unit}" "/etc/systemd/system/${unit}"
    snapshot_path "${migration_dir}" "${unit}.d" "/etc/systemd/system/${unit}.d"
  done
  for binary in docker dockerd containerd containerd-shim-runc-v2 ctr runc docker-init docker-proxy; do snapshot_path "${migration_dir}" "${binary}" "/usr/local/bin/${binary}"; done
  snapshot_path "${migration_dir}" installed.json "${state_dir}/installed.json"
  if systemctl is-active --quiet docker.service; then
    docker_local ps -q --no-trunc >"${migration_dir}/running-containers"
    docker_local info --format '{{.ID}}' >"${migration_dir}/engine-id"
    docker_local info --format '{{.DockerRootDir}}' >"${migration_dir}/data-root"
  elif [[ -n "${previous_state_file}" ]]; then jq -r '.dataRoot // "/var/lib/docker"' "${previous_state_file}" >"${migration_dir}/data-root"; fi
  # No control-plane mutation occurs before this complete metadata barrier.
  : >"${migration_dir}/metadata-ready"
  rm -f -- "${pending_file}"
}

stop_runtime_units() {
  local unit
  for unit in docker.service docker.socket containerd.service; do stop_unit "${unit}" || return 1; done
  for unit in docker.service docker.socket containerd.service; do
    systemctl is-active --quiet "${unit}" && return 1
    [[ "$(systemd_property "${unit}" MainPID)" =~ ^(0|)$ ]] || return 1
  done
  return 0
}

restore_unit_states() {
  local root="$1" unit enabled
  for unit in containerd.service docker.socket docker.service; do
    [[ "$(systemd_property "${unit}" LoadState)" != not-found ]] || continue
    if [[ -f "${root}/${unit}.enabled" ]]; then systemctl enable "${unit}" >/dev/null || return 1
    else
      if systemctl is-enabled --quiet "${unit}"; then systemctl disable "${unit}" >/dev/null || return 1; fi
    fi
  done
  for unit in containerd.service docker.socket docker.service; do
    if [[ -f "${root}/${unit}.active" ]] && ! systemctl is-active --quiet "${unit}"; then systemctl start "${unit}" || return 1; fi
  done
}

resume_recorded_containers() {
  local root="$1" id
  [[ -s "${root}/running-containers" ]] || return 0
  while IFS= read -r id; do
    [[ "${id}" =~ ^[0-9a-f]{64}$ ]] || return 1
    if [[ "$(docker_local inspect --format '{{.State.Running}}' "${id}")" != true ]]; then docker_local start "${id}" >/dev/null || return 1; fi
  done <"${root}/running-containers"
}

install_versioned_binaries() {
  local binary temporary
  temporary="$(mktemp -d /usr/local/bin/.oneinstack-docker-links.XXXXXX)"
  for binary in docker dockerd containerd containerd-shim-runc-v2 ctr runc docker-init docker-proxy; do
    ln -s -- "${version_bin_dir}/${binary}" "${temporary}/${binary}"
    mv -Tf -- "${temporary}/${binary}" "/usr/local/bin/${binary}"
  done
  rmdir "${temporary}"
}
prepare_unit_files() {
  local unit file old_prefix="${previous_bin_dir}" source temporary
  if [[ -z "${old_prefix}" ]]; then write_unit_files; return; fi
  for unit in docker.service docker.socket containerd.service; do
    file="/etc/systemd/system/${unit}"
    if [[ ! -f "${file}" && -f "${state_dir}/preserved/paths/${unit}" ]]; then cp -a "${state_dir}/preserved/paths/${unit}" "${file}"; fi
    [[ -f "${file}" && ! -L "${file}" ]] || die "Managed unit is missing or a symlink."
    # Replace only the old managed executable prefix; preserve all administrator options.
    temporary="$(mktemp "${file}.oneinstack.XXXXXX")"
    sed "s#${old_prefix//./\\.}/#${version_bin_dir}/#g" "${file}" >"${temporary}"
    chmod --reference="${file}" "${temporary}"; chown --reference="${file}" "${temporary}"
    mv -f "${temporary}" "${file}"
    if [[ -d "${file}.d" ]]; then
      while IFS= read -r source; do
        [[ ! -L "${source}" ]] || die "Unit drop-in symlinks require explicit migration."
        temporary="$(mktemp "${source}.oneinstack.XXXXXX")"
        sed "s#${old_prefix//./\\.}/#${version_bin_dir}/#g" "${source}" >"${temporary}"
        chmod --reference="${source}" "${temporary}"; chown --reference="${source}" "${temporary}"; mv -f "${temporary}" "${source}"
      done < <(find "${file}.d" -maxdepth 1 -type f -name '*.conf' -print)
    fi
  done
}

normalize_runtime_permissions() {
  [[ -S "${docker_socket}" ]] || die "Docker API socket was not created."
  local owner mode data_root
  owner="$(stat -c '%u' "${docker_socket}")"; mode="$(stat -c '%a' "${docker_socket}")"
  [[ "${owner}" == 0 && ( "${mode}" == 660 || "${mode}" == 600 ) ]] || die "DOCKER_SOCKET_PERMISSIONS_UNSAFE: keep a root-owned private socket (0600/0660)."
  data_root="$(docker_local info --format '{{.DockerRootDir}}')"
  [[ "${data_root}" == /* && "$(realpath -m "${data_root}")" == "${data_root}" ]] || die "Docker data root is invalid."
  case "${data_root}" in /|/var|/var/lib|/data) die "Docker data root is too broad.";; esac
  if [[ -s "${migration_dir}/data-root" ]]; then [[ "${data_root}" == "$(cat "${migration_dir}/data-root")" ]] || die "Docker data root changed during upgrade."; fi
}

verify_runtime() {
  local pair expected_id live_id
  validate_security_binaries "${version_bin_dir}"
  systemctl is-active --quiet docker.service || die "Docker service is not active."
  pair="$(docker_version_pair)" || die "The local Docker API is unavailable."
  [[ "${pair}" == '29.10.1|29.10.1' ]] || die "Docker local client/server version mismatch."
  normalize_runtime_permissions
  local runtimes
  runtimes="$(docker_local info --format '{{json .Runtimes}}')"
  jq -e '.runc.status["org.opencontainers.runtime-spec.features"] | fromjson | .annotations | .["io.github.seccomp.libseccomp.version"]=="2.6.2" and .["com.cyphar.pathrs.libpathrs.version"]=="0.2.7" and .["org.opencontainers.runc.version"]=="1.6.0+oneinstack.security1"' <<<"${runtimes}" >/dev/null || die "DOCKER_RUNTIME_SECURITY_MISMATCH: daemon must actually use the pinned runc/libseccomp/libpathrs build."
  if [[ -s "${migration_dir}/engine-id" ]]; then
    expected_id="$(cat "${migration_dir}/engine-id")"; live_id="$(docker_local info --format '{{.ID}}')"
    [[ "${live_id}" == "${expected_id}" ]] || die "Docker daemon identity changed during upgrade."
  fi
}

write_state() {
  local temporary
  temporary="$(mktemp "${state_dir}/.installed.XXXXXX")"
  jq -n --arg component docker --arg cv "${component_version}" --arg version "${software_version}" --arg root "$(docker_local info --format '{{.DockerRootDir}}')" --arg runtime "${version_bin_dir}" --arg sha "${artifact_sha256}" --arg id "$(docker_local info --format '{{.ID}}')" --arg mode "${install_mode}" \
    '{component:$component,componentVersion:$cv,softwareVersion:$version,clientVersion:$version,serverVersion:$version,service:"docker",ownership:"managed",dataRoot:$root,runtimeBin:$runtime,engineID:$id,artifactSHA256:$sha,installMode:$mode,securityBuild:"oneinstack.security1-r5"}' >"${temporary}"
  chmod 0600 "${temporary}"; mv -f "${temporary}" "${state_dir}/installed.json"
}

clear_owned_recovery() {
  validate_recovery_owner "${migration_dir}"
  local owner=""
  [[ ! -f "${pending_file}" ]] || IFS= read -r owner <"${pending_file}"
  [[ -z "${owner}" || "${owner}" == "${ONEINSTACK_TASK_ID:-}" ]] || die "DOCKER_RECOVERY_OWNERSHIP_MISMATCH."
  rm -rf -- "${migration_dir}" || return 1
  rm -f -- "${pending_file}" || return 1
}

commit_migration() {
  [[ -d "${migration_dir}" ]] || return 0
  validate_recovery_owner "${migration_dir}"
  [[ -f "${migration_dir}/metadata-ready" ]] || die "DOCKER_RECOVERY_INCOMPLETE."
  : >"${migration_dir}/committed"
  clear_owned_recovery
}

restore_existing() {
  local owner key unit
  if [[ ! -d "${migration_dir}" ]]; then
    if [[ -f "${pending_file}" ]]; then IFS= read -r owner <"${pending_file}"; [[ "${owner}" == "${ONEINSTACK_TASK_ID:-}" ]] || die "DOCKER_RECOVERY_OWNERSHIP_MISMATCH."; rm -f "${pending_file}" || return 1; fi
    return 0
  fi
  validate_recovery_owner "${migration_dir}"
  [[ ! -f "${migration_dir}/committed" ]] || { clear_owned_recovery; return; }
  if [[ ! -f "${migration_dir}/metadata-ready" ]]; then clear_owned_recovery; return; fi
  if [[ -f "${migration_dir}/mutations-started" && ! -f "${migration_dir}/restored" ]]; then
    # Never remove or replace binaries/units/state while a daemon refuses to stop.
    stop_runtime_units || return 1
    for key in docker dockerd containerd containerd-shim-runc-v2 ctr runc docker-init docker-proxy; do restore_path "${migration_dir}" "${key}" "/usr/local/bin/${key}" || return 1; done
    for unit in docker.service docker.socket containerd.service; do
      restore_path "${migration_dir}" "${unit}" "/etc/systemd/system/${unit}" || return 1
      restore_path "${migration_dir}" "${unit}.d" "/etc/systemd/system/${unit}.d" || return 1
    done
    restore_path "${migration_dir}" installed.json "${state_dir}/installed.json" || return 1
    : >"${migration_dir}/restored" || return 1
  fi
  systemctl daemon-reload || return 1
  restore_unit_states "${migration_dir}" || return 1
  resume_recorded_containers "${migration_dir}" || return 1
  clear_owned_recovery
}

restore_path() {
  local root="$1" key="$2" target="$3"
  rm -rf -- "${target}" || return 1
  if [[ -f "${root}/present/${key}" ]]; then cp -a -- "${root}/paths/${key}" "${target}" || return 1; fi
}

remove_state() { rm -f -- "${state_dir}/installed.json"; }

install_apt_runtime_dependencies() (
  set -Eeuo pipefail
  local package_root="$1" local_repo package index=0 package_arch root_lines
  require_command dpkg-deb
  local -a roots=() missing=() packages=()
  root_lines="$(docker_dependency_roots)"
  mapfile -t roots <<<"${root_lines}"
  for package in "${roots[@]}"; do
    [[ "$(dpkg-query -W -f='${Status}' "${package}" 2>/dev/null || true)" == 'install ok installed' ]] || missing+=("${package}")
  done
  ((${#missing[@]} > 0)) || return 0
  local_repo="$(mktemp -d /var/tmp/oneinstack-docker-apt.XXXXXX)"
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
  mapfile -t roots < <(docker_dependency_roots)
  for package in "${roots[@]}"; do
    rpm -q "${package}" >/dev/null 2>&1 || missing+=("${package}")
  done
  ((${#missing[@]} > 0)) || return 0
  [[ -f "${package_root}/repodata/repomd.xml" ]] || die "OFFLINE_DEPENDENCY_MISSING: rebuild the Docker Bundle with native RPM repository metadata."
  local_repo="$(mktemp -d /var/tmp/oneinstack-docker-rpm.XXXXXX)"
  trap 'rm -rf -- "${local_repo}"' EXIT
  install -d -m 0750 -- "${local_repo}/repos" "${local_repo}/cache" "${local_repo}/persist"
  cat >"${local_repo}/repos/tengine.repo" <<EOF
[oneinstack-docker-local]
name=Checked Docker offline dependencies
baseurl=file://${package_root}
enabled=1
gpgcheck=1
metadata_expire=-1
EOF
  # Only missing roots become requests. Installed system packages may satisfy
  # dependencies; do not force every closure RPM into a system-wide upgrade.
  "${package_manager}" --noplugins --disablerepo='*' --enablerepo=oneinstack-docker-local \
    --setopt="reposdir=${local_repo}/repos" --setopt="cachedir=${local_repo}/cache" \
    --setopt="persistdir=${local_repo}/persist" --setopt=install_weak_deps=False \
    install -y "${missing[@]}" || die "OFFLINE_DEPENDENCY_MISSING: local Docker runtime roots or trusted native RPM signing keys are missing."
)
