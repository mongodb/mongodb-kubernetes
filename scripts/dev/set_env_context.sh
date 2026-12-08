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

# A task can select another architecture than the variant context sets. The context file
# sets the variant default, so the selection is applied on top of it every time the
# context is loaded. Scripts that load the context again, such as the Honeycomb install,
# would otherwise undo the selection.
# shellcheck disable=SC1091
source "${script_dir}/../funcs/operator_deployment"
apply_architecture_override
