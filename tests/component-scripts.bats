#!/usr/bin/env bats

setup() {
  PROJECT_DIR="$(cd "${BATS_TEST_DIRNAME}/.." && pwd)"
  REGISTRY_ROOT="${PROJECT_DIR}/script-registry/bundled"
  TEST_TMPDIR="${BATS_TEST_TMPDIR:-${TMPDIR:-/tmp}}"
  TEST_WORK="$(mktemp -d "${TEST_TMPDIR}/one-components.XXXXXX")"
  export ONEINSTACK_COMPONENT_STATE="${TEST_WORK}/state"
  export ONEINSTACK_TASK_ID="ci-contract-${BATS_TEST_NUMBER}-${RANDOM}"
  COMPONENTS=(nginx mysql php redis)
  REQUIRED_BIN="${TEST_WORK}/required-bin"
  mkdir -p "${REQUIRED_BIN}"
  if ! command -v curl >/dev/null 2>&1; then
    printf '%s\n' '#!/usr/bin/env bash' 'exit 64' >"${REQUIRED_BIN}/curl"
    chmod 0755 "${REQUIRED_BIN}/curl"
    PATH="${REQUIRED_BIN}:${PATH}"
    export PATH
  fi
}

teardown() {
  rm -rf -- "${TEST_WORK}"
}

component_version() {
  case "$1" in
    nginx) printf '%s' "1.30.8" ;;
    mysql) printf '%s' "8.0.46" ;;
    php) printf '%s' "8.3.37" ;;
    redis) printf '%s' "7.4.12" ;;
    *) return 1 ;;
  esac
}

component_root() {
  local version
  version="$(jq -er --arg component "$1" \
    '.packages[] | select(.component == $component) | .version' \
    "${REGISTRY_ROOT}/production-lock.json")" || return 1
  printf '%s/%s/%s' "${REGISTRY_ROOT}" "$1" "${version}"
}

run_validated_common() {
  local component="$1"
  local common
  common="$(component_root "${component}")/scripts/common.sh"
  run env \
    SOFTWARE_VERSION="$(component_version "${component}")" \
    MYSQL_PASSWORD="ComponentCi!2026" \
    REDIS_PASSWORD="RedisCi!2026" \
    bash -euc 'source "$1"; validate_inputs' _ "${common}"
}

@test "component packages are checksum-complete and actions are executable shell" {
  local component root action
  for component in "${COMPONENTS[@]}"; do
    root="$(component_root "${component}")"
    run bash -c 'cd "$1" && sha256sum --check files.sha256' _ "${root}"
    if [ "$status" -ne 0 ]; then
      echo "${component}: ${output}" >&3
    fi
    [ "$status" -eq 0 ]
    for action in precheck install configure verify rollback uninstall; do
      [ -f "${root}/scripts/${action}.sh" ]
      run bash -n "${root}/scripts/${action}.sh"
      [ "$status" -eq 0 ]
    done
  done
}

@test "valid component parameters pass package validation" {
  local component
  for component in "${COMPONENTS[@]}"; do
    run_validated_common "${component}"
    if [ "$status" -ne 0 ]; then
      echo "${component}: ${output}" >&3
    fi
    [ "$status" -eq 0 ]
  done
}

@test "unsupported versions and broad install paths fail closed" {
  local component common
  for component in "${COMPONENTS[@]}"; do
    common="$(component_root "${component}")/scripts/common.sh"
    run env SOFTWARE_VERSION="0.0-invalid" bash -euc 'source "$1"; validate_inputs' _ "${common}"
    [ "$status" -ne 0 ]
    [[ "$output" == *"Unsupported"* || "$output" == *"VERSION_UNSUPPORTED"* ]]

    run env \
      SOFTWARE_VERSION="$(component_version "${component}")" \
      INSTALL_DIR="/usr/local" \
      MYSQL_PASSWORD="ComponentCi!2026" \
      bash -euc 'source "$1"; validate_inputs' _ "${common}"
    [ "$status" -ne 0 ]
    [[ "$output" == *"too broad"* ]]
  done
}

@test "database ports and secrets reject unsafe values" {
  local mysql_common redis_common
  mysql_common="$(component_root mysql)/scripts/common.sh"
  redis_common="$(component_root redis)/scripts/common.sh"

  run env SOFTWARE_VERSION="$(component_version mysql)" MYSQL_PORT="70000" MYSQL_PASSWORD="ComponentCi!2026" \
    bash -euc 'source "$1"; validate_inputs' _ "${mysql_common}"
  [ "$status" -ne 0 ]
  [[ "$output" == *"Invalid MYSQL_PORT"* ]]

  run env SOFTWARE_VERSION="$(component_version mysql)" MYSQL_PASSWORD='bad password;rm' \
    bash -euc 'source "$1"; validate_inputs' _ "${mysql_common}"
  [ "$status" -ne 0 ]
  [[ "$output" == *"MYSQL_PASSWORD"* ]]

  run env SOFTWARE_VERSION="$(component_version redis)" REDIS_PORT="0" \
    bash -euc 'source "$1"; validate_inputs' _ "${redis_common}"
  [ "$status" -ne 0 ]
  [[ "$output" == *"Invalid REDIS_PORT"* ]]

  run env SOFTWARE_VERSION="$(component_version redis)" REDIS_PASSWORD='bad password;rm' \
    bash -euc 'source "$1"; validate_inputs' _ "${redis_common}"
  [ "$status" -ne 0 ]
  [[ "$output" == *"REDIS_PASSWORD"* ]]
}

@test "precheck emits valid monotonic FD3 progress on the declared Debian 12 profile" {
  command -v jq >/dev/null
  local component precheck progress previous percent event_count progress_path
  local manager_bin="${TEST_WORK}/progress-manager-bin"
  mkdir -p "${manager_bin}"
  # This existing case checks FD3 JSON shape, not a running service. Model the
  # manager capabilities now required by Redis; native lifecycle acceptance
  # separately exercises real systemd, including legacy systemd 219.
  cat >"${manager_bin}/systemctl" <<'SCRIPT'
#!/usr/bin/env bash
case "${1:-}" in
  --version) printf '%s\n' 'systemd 249 (progress contract fixture)' ;;
  show-environment) exit 0 ;;
  show)
    for argument in "$@"; do
      case "${argument}" in --property=*) property="${argument#*=}" ;; esac
    done
    case "${property:-}" in
      EnvironmentFiles) exit 0 ;;
      LoadState) printf 'LoadState=not-found\n' ;;
      ActiveState) printf 'ActiveState=inactive\n' ;;
      MainPID) printf 'MainPID=0\n' ;;
      *) printf '%s=\n' "${property}" ;;
    esac
    ;;
  *) exit 1 ;;
esac
SCRIPT
  chmod 0755 "${manager_bin}/systemctl"
  for component in "${COMPONENTS[@]}"; do
    precheck="$(component_root "${component}")/scripts/precheck.sh"
    progress="${TEST_WORK}/${component}-progress.jsonl"
    progress_path="${PATH}"
    case "${component}" in mysql|redis) progress_path="${manager_bin}:${PATH}" ;; esac
    run env \
      PATH="${progress_path}" \
      SOFTWARE_VERSION="$(component_version "${component}")" \
      MYSQL_PASSWORD="ComponentCi!2026" \
      REDIS_PASSWORD="RedisCi!2026" \
      bash -c 'exec 3>"$2"; export ONEINSTACK_PROGRESS_FD=3; exec bash "$1"' \
      _ "${precheck}" "${progress}"
    if [ "$status" -ne 0 ]; then
      echo "${component}: ${output}" >&3
    fi
    [ "$status" -eq 0 ]
    [ -s "${progress}" ]

    previous=-1
    event_count=0
    while IFS= read -r line; do
      run jq -e '.type == "progress" and (.percent | type == "number") and (.code | type == "string") and (.message | type == "string")' <<<"${line}"
      [ "$status" -eq 0 ]
      percent="$(jq -r '.percent' <<<"${line}")"
      [ "${percent}" -ge "${previous}" ]
      [ "${percent}" -ge 0 ]
      [ "${percent}" -le 100 ]
      previous="${percent}"
      event_count=$((event_count + 1))
    done <"${progress}"
    [ "${event_count}" -ge 3 ]
    [ "${previous}" -eq 100 ]
  done
}

@test "network and checksum failures stop before archive extraction" {
  local fake_bin component common
  fake_bin="${TEST_WORK}/fake-download-bin"
  mkdir -p "${fake_bin}"
  cat >"${fake_bin}/curl" <<'SCRIPT'
#!/usr/bin/env bash
set -euo pipefail
destination=""
while [[ $# -gt 0 ]]; do
  case "$1" in
    --output) destination="$2"; shift 2 ;;
    *) shift ;;
  esac
done
[[ -n "${destination}" ]]
printf '%s\n' "corrupted component archive" >"${destination}"
SCRIPT
  chmod 0755 "${fake_bin}/curl"
  printf '%s\n' '#!/usr/bin/env bash' 'exit 64' >"${fake_bin}/gpg"
  chmod 0755 "${fake_bin}/gpg"

  for component in "${COMPONENTS[@]}"; do
    common="$(component_root "${component}")/scripts/common.sh"
    run env \
      PATH="${fake_bin}:${PATH}" \
      SOFTWARE_VERSION="$(component_version "${component}")" \
      bash -euc '
        source "$1"
        validate_inputs
        if [[ "$3" == redis ]]; then
          work_dir="$(dirname -- "$2")"
          resolve_source
        else
          download_verified "$2"
        fi
      ' _ "${common}" "${TEST_WORK}/${component}.archive" "${component}"
    [ "$status" -ne 0 ]
    [[ "$output" == *"checksum"* || "$output" == *"SHA-256 mismatch"* ]]
  done

  cat >"${fake_bin}/curl" <<'SCRIPT'
#!/usr/bin/env bash
exit 7
SCRIPT
  chmod 0755 "${fake_bin}/curl"
  common="$(component_root nginx)/scripts/common.sh"
  run env PATH="${fake_bin}:${PATH}" SOFTWARE_VERSION="1.30.8" \
    bash -euc 'source "$1"; validate_inputs; download_verified "$2"' \
    _ "${common}" "${TEST_WORK}/network-failure.archive"
  [ "$status" -ne 0 ]
}

@test "rollback restores previous component files without touching other paths" {
  local fake_bin component common root
  fake_bin="${TEST_WORK}/fake-system-bin"
  mkdir -p "${fake_bin}"
  cat >"${fake_bin}/systemctl" <<'SCRIPT'
#!/usr/bin/env bash
case "${1:-}" in
  is-active|is-enabled|show-environment) exit 1 ;;
  show)
    property=; unit=; previous=; value_only=false
    for argument in "$@"; do
      if [[ "${previous}" == -p || "${previous}" == --property ]]; then property="${argument}"; fi
      case "${argument}" in
        --property=*) property="${argument#*=}" ;;
        --value) value_only=true ;;
        *.service) unit="${argument}" ;;
      esac
      previous="${argument}"
    done
    case "${property:-}" in
      FragmentPath) value="${OI_CONTRACT_MYSQL_UNIT:-}" ;;
      ExecStart)
        if [[ "${unit}" == oneinstack-nginx.service ]]; then value="{ path=${OI_CONTRACT_NGINX_BINARY} ; }"
        else value="{ path=${OI_CONTRACT_MYSQL_INSTALL:-}/bin/mysqld ; }"; fi
        ;;
      User) value=nobody ;;
      Group) value=nogroup ;;
      MainPID) value=0 ;;
      ActiveState) value=inactive ;;
      UnitFileState) value=disabled ;;
      LoadState) value=loaded ;;
      *) value= ;;
    esac
    if [[ "${value_only}" == true ]]; then printf '%s\n' "${value}"; else printf '%s=%s\n' "${property}" "${value}"; fi
    ;;
  *) exit 0 ;;
esac
SCRIPT
  chmod 0755 "${fake_bin}/systemctl"

  for component in "${COMPONENTS[@]}"; do
    common="$(component_root "${component}")/scripts/common.sh"
    root="${TEST_WORK}/rollback-${component}"
    run env \
      PATH="${fake_bin}:${PATH}" \
      SOFTWARE_VERSION="$(component_version "${component}")" \
      INSTALL_DIR="${root}/install" \
      DATA_DIR="${root}/data" \
      LOG_DIR="${root}/logs" \
      ONEINSTACK_COMPONENT_STATE="${root}/state" \
      bash -euc '
        source "$1"
        component="$2"
        root="$3"
        unit_file="${root}/${component}.service"
        config_file="${root}/my.cnf"
        # External host services are outside this isolated file rollback contract.
        case "${component}" in
          nginx) snapshot_external_nginx() { :; } ;;
          mysql) snapshot_external_mysql() { :; } ;;
          php)
            snapshot_external_php() { :; }
            stop_external_php() { :; }
            managed_control_unit() { return 1; }
            mkdir -p "${state_dir}"
            : >"${state_dir}/managed"
            printf "%s" "${ONEINSTACK_TASK_ID}" >"${active_operation_file}"
            ;;
          redis) snapshot_external_redis() { :; } ;;
        esac
        mkdir -p "${install_dir}"
        printf old >"${install_dir}/marker"
        [[ "${component}" == php ]] || printf old-unit >"${unit_file}"
        [[ "${component}" != mysql ]] || printf old-config >"${config_file}"
        # Model a stopped managed layout; the native lifecycle profiles separately
        # attest actual binaries, service identities and authenticated database data.
        case "${component}" in
          nginx)
            mkdir -p "${install_dir}/sbin" "${install_dir}/conf" "${state_dir}"
            printf "#!/bin/sh\nexit 0\n" >"${nginx_binary}"
            chmod 0755 "${nginx_binary}"
            printf "events {}\nhttp {}\n" >"${install_dir}/conf/nginx.conf"
            printf "%s\n" "${software_version}" >"${state_dir}/version"
            export OI_CONTRACT_NGINX_BINARY="${nginx_binary}"
            ;;
          mysql)
            run_user=nobody; run_group=nogroup
            mkdir -p "${install_dir}/bin" "${state_dir}" "${data_dir}/mysql"
            printf "#!/bin/sh\nprintf \"mysqld Ver 8.0.45 fixture\\n\"\n" >"${install_dir}/bin/mysqld"
            chmod 0755 "${install_dir}/bin/mysqld"
            printf "8.0.45\n" >"${state_dir}/version"
            export OI_CONTRACT_MYSQL_UNIT="${unit_file}" OI_CONTRACT_MYSQL_INSTALL="${install_dir}"
            ;;
        esac
        prepare_rollback
        mkdir -p "${install_dir}"
        printf new >"${install_dir}/marker"
        [[ "${component}" == php ]] || printf new-unit >"${unit_file}"
        case "${component}" in
          nginx) nginx_security_after ;;
          mysql) mysql_record_pending ;;
        esac
        restore_rollback
        [[ "$(cat "${install_dir}/marker")" == old ]]
        [[ "${component}" == php ]] || [[ "$(cat "${unit_file}")" == old-unit ]]
        [[ "${component}" != mysql ]] || [[ "$(cat "${config_file}")" == old-config ]]
      ' _ "${common}" "${component}" "${root}"
    if [ "$status" -ne 0 ]; then
      echo "${component}: ${output}" >&3
    fi
    [ "$status" -eq 0 ]
  done
}
