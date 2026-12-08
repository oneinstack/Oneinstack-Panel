#!/usr/bin/env bash
set -Eeuo pipefail
source "$(dirname "$0")/common.sh"
require_root
load_persisted_parameters
validate_host
validate_scalar_inputs
validate_runtime
# Only a completed verification commits this task. A delayed rollback callback
# must not replace the healthy runtime or private JDK after success.
if [[ -r "${rollback_attempt_file}" && "$(cat "${rollback_attempt_file}")" == "${ONEINSTACK_TASK_ID:-manual}" ]]; then
  # The healthy-runtime commit precedes best-effort cleanup. A cleanup error
  # must not authorize a delayed callback to replace an already verified JDK.
  rm -f -- "${rollback_attempt_file}"
  commit_managed_data_layout || printf 'WARNING: verified Tomcat data-layout recovery cleanup remains pending.\n' >&2
  commit_transaction_path_acl || printf 'WARNING: verified Tomcat ACL transaction cleanup remains pending.\n' >&2
  rm -rf -- "${rollback_root}/previous-install" "${rollback_root}/previous-jdk" "${rollback_root}/current-install" || printf 'WARNING: verified Tomcat runtime snapshot cleanup remains pending.\n' >&2
fi
printf 'component=tomcat\nsoftwareVersion=%s\njdkVersion=%s\njavaHome=%s\nservice=active\nport=%s\n' \
  "${software_version}" "${jdk_version}" "${java_home}" "${tomcat_port}"
