#!/usr/bin/env bash

set -Eeou pipefail
test "${MDB_BASH_DEBUG:-0}" -eq 1 && set -x

# shellcheck disable=1091
source scripts/funcs/errors

script_name=$(readlink -f "${BASH_SOURCE[0]}")
script_dir=$(dirname "${script_name}")

# Plain source: `source ... || return 1` would turn off set -e inside devenv.
# shellcheck disable=SC1091
source "${script_dir}/devenv"
