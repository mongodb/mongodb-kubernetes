#!/usr/bin/env bats

setup() {
  cd "$BATS_TEST_DIRNAME/../../../.."
  unset MDB_STATIC_GA_INTERNAL MDB_CUSTOM_AGENT_URL AGENT_VERSION TEST_NAME
}

@test "legacy static leaves agent selection to the version resolver" {
  source scripts/dev/contexts/variables/static_ga_agent
  [[ -z "${MDB_CUSTOM_AGENT_URL:-}" && -z "${AGENT_VERSION:-}" ]]
}

@test "static-ga sets a matching agent version and archive" {
  export MDB_STATIC_GA_INTERNAL=true
  source scripts/dev/contexts/variables/static_ga_agent
  [[ -n "$AGENT_VERSION" && "$MDB_CUSTOM_AGENT_URL" == *"agent-${AGENT_VERSION}."* ]]
}

@test "the agent image task publishes the static-ga pin" {
  task=$(awk '
    $0 ~ /^  - name: build_agent_images_ubi$/ { in_task = 1; next }
    in_task && $0 ~ /^  - name: / { exit }
    in_task { print }
  ' .evergreen.yml)
  [[ "$task" == *"binary: scripts/release/publish_static_ga_agent.sh"* ]]
  [[ "$task" == *"agent_version: all"* ]]

  script=$(<scripts/release/publish_static_ga_agent.sh)
  [[ "$script" == *"source scripts/dev/set_env_context.sh"* ]]
  [[ "$script" == *"source scripts/dev/contexts/variables/static_ga_agent"* ]]
  context_line=$(grep -n 'source scripts/dev/set_env_context.sh' <<<"$script" | head -1 | cut -d: -f1)
  pin_line=$(grep -n 'source scripts/dev/contexts/variables/static_ga_agent' <<<"$script" | head -1 | cut -d: -f1)
  (( context_line < pin_line ))
  [[ "$script" == *'--version current'* ]]
  [[ "$script" == *'--platform linux/amd64'* && "$script" == *'--no-sign'* ]]
  [[ "$script" == *'--build-scenario "${BUILD_SCENARIO}"'* ]]
  [[ "$script" != *'BUILD_SCENARIO_OVERRIDE=staging'* ]]
}

@test "proxy fixtures pin the agent only for their own operator installation" {
  source scripts/funcs/operator_deployment
  set +u
  export AGENT_VERSION=default
  for TEST_NAME in e2e_replica_set_mongodb_proxy e2e_om_appdb_mongodb_proxy; do
    get_operator_helm_values >"$BATS_TEST_TMPDIR/values"
    grep -qF 'agent.customAgentUrl=https://' "$BATS_TEST_TMPDIR/values"
    ! grep -qF 'agent.version=default ' "$BATS_TEST_TMPDIR/values"
    [[ "$AGENT_VERSION" == default && -z "${MDB_CUSTOM_AGENT_URL:-}" && -z "${MDB_STATIC_GA_INTERNAL:-}" ]]
  done
  TEST_NAME=e2e_operator_proxy
  values=$(get_operator_helm_values)
  [[ "$values" == *"agent.version=default "* && "$values" == *"agent.customAgentUrl= "* ]]
}
