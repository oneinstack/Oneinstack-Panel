#!/usr/bin/env bash
# Task-owned runtime masks prevent vendor package scripts from starting a
# scanner/updater before database and policy validation. Never replace an
# administrator's runtime unit or mask, and release only our exact symlinks.

offline_native_units() {
  printf '%s\n' clamav-daemon.service clamav-daemon.socket clamav-freshclam.service clamav-freshclam.timer \
    clamd.service clamd@.service clamd@scan.service clamd@.socket clamd@scan.socket freshclam.service freshclam.timer
}

offline_native_masks_begin() {
  [[ "${install_mode}" == offline ]] || return 0
  security_owner
  local unit path target="${security_point}/native-start-mask" load_state
  : >"${target}"
  chmod 0644 "${target}"
  while IFS= read -r unit; do
    path="/run/systemd/system/${unit}"
    if [[ "${unit}" != *@.* ]]; then
      ! systemctl is-active --quiet "${unit}" || die 'CLAMAV_OFFLINE_NATIVE_MIGRATION_UNQUALIFIED: stop native vendor scanner services before this offline action.'
    fi
    if [[ -e "${path}" || -L "${path}" ]]; then
      load_state="$(systemctl_property "${unit}" LoadState)"
      [[ "${load_state}" == masked ]] || die "CLAMAV_OFFLINE_NATIVE_UNIT_CONFLICT: preserve existing runtime override ${path}."
      continue
    fi
    # Record before linking so interruption cannot leave an untracked mask.
    printf '%s\n' "${unit}" >>"${security_point}/native-start-masks"
    ln -s -- "${target}" "${path}" || die 'CLAMAV_OFFLINE_MASK_FAILED: native start protection could not be installed.'
  done < <(offline_native_units)
  systemctl daemon-reload || die 'CLAMAV_OFFLINE_MASK_FAILED: systemd could not load native start protection.'
}

offline_native_masks_end() {
  [[ -f "${security_point}/native-start-masks" ]] || return 0
  local unit path target="${security_point}/native-start-mask"
  while IFS= read -r unit; do
    [[ "${unit}" =~ ^[A-Za-z0-9@._-]+$ ]] || return 1
    path="/run/systemd/system/${unit}"
    if [[ -e "${path}" || -L "${path}" ]]; then
      [[ -L "${path}" && "$(readlink -- "${path}")" == "${target}" ]] || {
        printf 'ERROR: CLAMAV_OFFLINE_MASK_CHANGED: preserve external runtime unit %s and the owned recovery point.\n' "${path}" >&2; return 1;
      }
      rm -- "${path}" || return 1
    fi
  done <"${security_point}/native-start-masks"
  systemctl daemon-reload || return 1
  rm -f -- "${security_point}/native-start-masks" "${target}"
}
