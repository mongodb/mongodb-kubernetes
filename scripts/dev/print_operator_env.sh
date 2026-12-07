#!/usr/bin/env bash

set -Eeou pipefail

# NOTE: these are the env vars which are required to run the operator, either via a pod or locally
# This is not used by E2E evergreen, only when running tests "locally"

UBI_IMAGE_SUFFIX="-ubi"

# Convert context variables to variables required by the operator binary
# MDB_OPERATOR_IMAGE must match what 'make operator-image' pushes (see build_info.json patch scenario and Makefile DEV_VERSION)
# and what Helm uses (registry/name:version+build) so migration dry-run Jobs can use it.
function print_operator_env() {
  echo "OPERATOR_ENV=\"${OPERATOR_ENV}\"
MDB_OPERATOR_IMAGE=\"${OPERATOR_REGISTRY:-${REGISTRY}}/mongodb-kubernetes:${DEV_VERSION:-${OPERATOR_VERSION:-latest}}${OPERATOR_BUILD:-}\"
WATCH_NAMESPACE=\"${WATCH_NAMESPACE}\"
NAMESPACE=\"${NAMESPACE}\"
IMAGE_PULL_POLICY=\"Always\"
MONGODB_ENTERPRISE_DATABASE_IMAGE=\"${MONGODB_ENTERPRISE_DATABASE_IMAGE:-${DATABASE_REGISTRY}/mongodb-kubernetes-database}\"
INIT_DATABASE_IMAGE_REPOSITORY=\"${INIT_DATABASE_REGISTRY}/mongodb-kubernetes-init-database\"
INIT_DATABASE_VERSION=\"${INIT_DATABASE_VERSION}\"
DATABASE_VERSION=\"${DATABASE_VERSION}\"
OPS_MANAGER_IMAGE_REPOSITORY=\"${OPS_MANAGER_REGISTRY}/mongodb-enterprise-ops-manager${UBI_IMAGE_SUFFIX}\"
INIT_OPS_MANAGER_IMAGE_REPOSITORY=\"${INIT_OPS_MANAGER_REGISTRY}/mongodb-kubernetes-init-ops-manager\"
INIT_OPS_MANAGER_VERSION=\"${INIT_OPS_MANAGER_VERSION}\"
OPS_MANAGER_IMAGE_PULL_POLICY=\"Always\"
MONGODB_IMAGE=\"mongodb-enterprise-server\"
MONGODB_AGENT_VERSION=\"${MONGODB_AGENT_VERSION:-}\"
MONGODB_REPO_URL=\"${MONGODB_REPO_URL:-}\"
IMAGE_PULL_SECRETS=\"image-registries-secret\"
MDB_DEFAULT_ARCHITECTURE=\"${MDB_DEFAULT_ARCHITECTURE:-non-static}\"
MDB_DEFAULT_IMAGE_TYPE=\"${MDB_DEFAULT_IMAGE_TYPE:-}\"
MDB_OPERATOR_TELEMETRY_COLLECTION_FREQUENCY=\"${MDB_OPERATOR_TELEMETRY_COLLECTION_FREQUENCY:-1m}\"
MDB_OPERATOR_TELEMETRY_SEND_ENABLED=\"${MDB_OPERATOR_TELEMETRY_SEND_ENABLED:-false}\"
MDB_COMMUNITY_IMAGE=\"${MDB_COMMUNITY_IMAGE}\"
MDB_COMMUNITY_REPO_URL=\"${MDB_COMMUNITY_REPO_URL}\"
MDB_COMMUNITY_AGENT_IMAGE=\"${MDB_COMMUNITY_AGENT_IMAGE}\"
MDB_COMMUNITY_IMAGE_TYPE=\"${MDB_COMMUNITY_IMAGE_TYPE}\"
VERSION_UPGRADE_HOOK_IMAGE=\"${VERSION_UPGRADE_HOOK_IMAGE}\"
READINESS_PROBE_IMAGE=\"${READINESS_PROBE_IMAGE}\"
MDB_SEARCH_VERSION=\"${MDB_SEARCH_VERSION}\"
MDB_SEARCH_NAME=\"${MDB_SEARCH_NAME}\"
MDB_SEARCH_REPO_URL=\"${MDB_SEARCH_REPO_URL}\"
MDB_ENVOY_IMAGE=\"${MDB_ENVOY_IMAGE:-}\"
MDB_SEARCH_METRICS_FORWARDER_IMAGE=\"${MDB_SEARCH_METRICS_FORWARDER_IMAGE:-}\"
MDB_VOYAGEAI_REPO_URL=\"${MDB_VOYAGEAI_REPO_URL:-}\"
OPERATOR_NAME=\"${OPERATOR_NAME}\"
"

  if [[ "${AGENT_IMAGE:-}" != "" ]]; then
    echo "AGENT_IMAGE=${AGENT_IMAGE}"
  else
    echo "AGENT_IMAGE=\"quay.io/mongodb/mongodb-agent${UBI_IMAGE_SUFFIX}:${AGENT_VERSION:-}\""
  fi

  if [[ "${KUBECONFIG:-""}" != "" ]]; then
    echo "KUBECONFIG=${KUBECONFIG}"
  fi

  if [[ "${MDB_OPERATOR_TELEMETRY_SEND_FREQUENCY:-""}" != "" ]]; then
    echo "MDB_OPERATOR_TELEMETRY_SEND_FREQUENCY=${MDB_OPERATOR_TELEMETRY_SEND_FREQUENCY}"
  fi

  if [[ "${MDB_OPERATOR_TELEMETRY_SEND_BASEURL:-""}" != "" ]]; then
    echo "MDB_OPERATOR_TELEMETRY_SEND_BASEURL=${MDB_OPERATOR_TELEMETRY_SEND_BASEURL}"
  fi

  if [[ "${MDB_AGENT_VERSION:-""}" != "" ]]; then
    echo "MDB_AGENT_VERSION=${MDB_AGENT_VERSION}"
  fi

  if [[ "${MDB_CUSTOM_AGENT_URL:-""}" != "" ]]; then
    echo "MDB_CUSTOM_AGENT_URL=${MDB_CUSTOM_AGENT_URL}"
  fi
  if [[ -n "${MDB_STATIC_GA_TEST_AGENT_IMAGE:-}" ]]; then
    echo "MDB_STATIC_GA_TEST_AGENT_IMAGE=${MDB_STATIC_GA_TEST_AGENT_IMAGE}"
  fi

  if [[ "${MDB_AGENT_DEBUG:-""}" != "" ]]; then
    echo "MDB_AGENT_DEBUG=${MDB_AGENT_DEBUG}"
  fi

    if [[ "${MDB_AGENT_DEBUG_IMAGE:-""}" != "" ]]; then
      echo "MDB_AGENT_DEBUG_IMAGE=${MDB_AGENT_DEBUG_IMAGE}"
    fi

  if [[ "${KUBE_CONFIG_PATH:-""}" != "" ]]; then
    echo "KUBE_CONFIG_PATH=${KUBE_CONFIG_PATH}"
  fi

  if [[ "${PERFORM_FAILOVER:-""}" != "" ]]; then
    echo "PERFORM_FAILOVER=${PERFORM_FAILOVER}"
  fi

  if [[ "${OM_DEBUG_HTTP:-""}" != "" ]]; then
    echo "OM_DEBUG_HTTP=${OM_DEBUG_HTTP}"
  fi

  if [[ "${OPS_MANAGER_MONITOR_APPDB:-""}" != "" ]]; then
    echo "OPS_MANAGER_MONITOR_APPDB=${OPS_MANAGER_MONITOR_APPDB}"
  fi

  if [[ "${OPERATOR_ENV:-""}" != "" ]]; then
    echo "OPERATOR_ENV=${OPERATOR_ENV}"
  fi

  if [[ "${MDB_OM_VERSION_MAPPING_PATH:-""}" != "" ]]; then
    echo "MDB_OM_VERSION_MAPPING_PATH=${MDB_OM_VERSION_MAPPING_PATH}"
  fi

  if [[ "${MDB_AGENT_IMAGE_REPOSITORY:-""}" != "" ]]; then
    echo "MDB_AGENT_IMAGE_REPOSITORY=${MDB_AGENT_IMAGE_REPOSITORY}"
  fi

  if [[ "${MDB_MAX_CONCURRENT_RECONCILES:-""}" != "" ]]; then
    echo "MDB_MAX_CONCURRENT_RECONCILES=${MDB_MAX_CONCURRENT_RECONCILES}"
  fi

  if [[ "${MANAGED_SECURITY_CONTEXT:-""}" != "" ]]; then
    echo "MANAGED_SECURITY_CONTEXT=${MANAGED_SECURITY_CONTEXT}"
  fi

  if [[ "${OPERATOR_NAME:-""}" != "" ]]; then
    echo "OPERATOR_NAME=${OPERATOR_NAME}"
  fi
}

print_operator_env
