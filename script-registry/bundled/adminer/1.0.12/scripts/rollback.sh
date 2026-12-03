#!/usr/bin/env bash
set -Eeuo pipefail
# shellcheck source-path=SCRIPTDIR
source "$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)/common.sh"
require_root
# Recovery uses the saved transaction paths and ACL identities, even when PHP
# or the Web Server is unavailable. It must not depend on runtime prechecks.
restore_transaction
printf 'Adminer rollback completed.\n'
