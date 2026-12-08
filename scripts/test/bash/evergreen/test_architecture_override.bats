#!/usr/bin/env bats

bats_require_minimum_version 1.5.0

# The legacy static smoke selects the legacy static architecture for one task.
# The selection must reach the operator installation, because that is what decides
# whether the operator renders the legacy static pods.

setup() {
  PROJECT_DIR="$(cd "$BATS_TEST_DIRNAME/../../../.." && pwd)"
  # shellcheck disable=SC1091
  source "$PROJECT_DIR/scripts/funcs/operator_deployment"

  export DATABASE_REGISTRY="registry.example.com/database"
  export OPERATOR_REGISTRY="registry.example.com/operator"
  export INIT_OPS_MANAGER_REGISTRY="registry.example.com/init-ops-manager"
  export INIT_DATABASE_REGISTRY="registry.example.com/init-database"
  export MDB_AGENT_REGISTRY="registry.example.com/agent"
  export OPS_MANAGER_REGISTRY="registry.example.com/ops-manager"
  export READINESS_PROBE_REGISTRY="registry.example.com/readiness-probe"
  export VERSION_UPGRADE_HOOK_REGISTRY="registry.example.com/version-upgrade-hook"
  export OPERATOR_VERSION="1.2.3"
  export INIT_OPS_MANAGER_VERSION="1.2.3"
  export INIT_DATABASE_VERSION="1.2.3"
  export DATABASE_VERSION="7.0.5"
  export AGENT_VERSION="11.12.0.7388-1"
  export MONGODB_REPO_URL="registry.example.com/mongodb-enterprise-server"
  export MDB_SEARCH_REPO_URL="registry.example.com/mongodb-search"
  export MDB_SEARCH_NAME="mongodb-search"
  export MDB_SEARCH_VERSION="8.0.0"
  export MDB_ENVOY_IMAGE="registry.example.com/envoy"
  export READINESS_PROBE_VERSION="1.2.3"
  export VERSION_UPGRADE_HOOK_VERSION="1.2.3"
  export MDB_SEARCH_METRICS_FORWARDER_IMAGE="registry.example.com/search-metrics-forwarder"
}

architecture_in_helm_values() {
  get_operator_helm_values | tr ' ' '\n' | grep '^operator.mdbDefaultArchitecture=' | cut -d= -f2
}

@test "the variant context selects the architecture when there is no override" {
  export MDB_DEFAULT_ARCHITECTURE="static-ga"

  apply_architecture_override

  [ "$MDB_DEFAULT_ARCHITECTURE" = "static-ga" ]
  [ "$(architecture_in_helm_values)" = "static-ga" ]
}

@test "the override selects the legacy static architecture" {
  export MDB_DEFAULT_ARCHITECTURE="static-ga"
  export MDB_ARCHITECTURE_OVERRIDE="static"

  apply_architecture_override

  [ "$MDB_DEFAULT_ARCHITECTURE" = "static" ]
  [ "$(architecture_in_helm_values)" = "static" ]
}

@test "the override also applies when the variant context selects no architecture" {
  unset MDB_DEFAULT_ARCHITECTURE
  export MDB_ARCHITECTURE_OVERRIDE="static"

  apply_architecture_override

  [ "$MDB_DEFAULT_ARCHITECTURE" = "static" ]
  [ "$(architecture_in_helm_values)" = "static" ]
}

@test "an empty override leaves the variant context alone" {
  export MDB_DEFAULT_ARCHITECTURE="non-static"
  export MDB_ARCHITECTURE_OVERRIDE=""

  apply_architecture_override

  [ "$MDB_DEFAULT_ARCHITECTURE" = "non-static" ]
  [ "$(architecture_in_helm_values)" = "non-static" ]
}

@test "an unset architecture still defaults to non-static" {
  unset MDB_DEFAULT_ARCHITECTURE
  unset MDB_ARCHITECTURE_OVERRIDE

  apply_architecture_override

  [ "$(architecture_in_helm_values)" = "non-static" ]
}

@test "loading the variant context keeps the task's architecture selection" {
  export MDB_ARCHITECTURE_OVERRIDE="static"

  repo_root="$(cd "$BATS_TEST_DIRNAME/../../../.." && pwd)"
  tmp_dir="$(mktemp -d "$BATS_TEST_TMPDIR/architecture-override.XXXXXX")"
  mkdir -p "${tmp_dir}/scripts/dev" "${tmp_dir}/scripts/funcs" "${tmp_dir}/.generated"
  cp "${repo_root}/scripts/dev/set_env_context.sh" "${repo_root}/scripts/dev/devenv" \
    "${tmp_dir}/scripts/dev/"
  cp "${repo_root}/scripts/funcs/operator_deployment" "${tmp_dir}/scripts/funcs/"
  printf 'export PROJECT_DIR="%s"\nexport MDB_DEFAULT_ARCHITECTURE="static-ga"\n' \
    "${tmp_dir}" >"${tmp_dir}/.generated/context.export.env"

  # A task loads the variant context more than once, for example when the Honeycomb
  # install sources it. The selection must survive every load.
  run bash -c "cd '${repo_root}' && \
    source '${tmp_dir}/scripts/dev/set_env_context.sh' && \
    source '${tmp_dir}/scripts/dev/set_env_context.sh' && \
    printf '%s' \"\${MDB_DEFAULT_ARCHITECTURE}\" >'${tmp_dir}/architecture'"

  [ "$status" -eq 0 ]
  [ "$(cat "${tmp_dir}/architecture")" = "static" ]
}

@test "loading the variant context keeps stdout clean" {
  export MDB_ARCHITECTURE_OVERRIDE="static"

  repo_root="$(cd "$BATS_TEST_DIRNAME/../../../.." && pwd)"
  tmp_dir="$(mktemp -d "$BATS_TEST_TMPDIR/architecture-override.XXXXXX")"
  mkdir -p "${tmp_dir}/scripts/dev" "${tmp_dir}/scripts/funcs" "${tmp_dir}/.generated"
  cp "${repo_root}/scripts/dev/set_env_context.sh" "${repo_root}/scripts/dev/devenv" \
    "${tmp_dir}/scripts/dev/"
  cp "${repo_root}/scripts/funcs/operator_deployment" "${tmp_dir}/scripts/funcs/"
  printf 'export PROJECT_DIR="%s"\nexport MDB_DEFAULT_ARCHITECTURE="static-ga"\n' \
    "${tmp_dir}" >"${tmp_dir}/.generated/context.export.env"

  # A script that loads the variant context can run inside a command substitution, so
  # the override message must not end up in the captured output.
  run --separate-stderr bash -c "cd '${repo_root}' && source '${tmp_dir}/scripts/dev/set_env_context.sh'"

  [ "$status" -eq 0 ]
  [ -z "$output" ]
  [[ "$stderr" == *"Architecture override"* ]]
}
