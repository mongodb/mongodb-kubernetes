#!/usr/bin/env bash

set -euo pipefail

# Publish the static-ga pin after the release.json agent build.
# A custom URL replaces that list, so this script is a separate call.
# The pin is one x86_64 tarball, so the image is amd64 and unsigned.

source scripts/dev/set_env_context.sh

if [[ "${BUILD_SCENARIO}" == "release" || -n "${MDB_CUSTOM_AGENT_URL:-}" ]]; then
  exit 0
fi

export MDB_STATIC_GA_INTERNAL=true
# shellcheck disable=SC1091
source scripts/dev/contexts/variables/static_ga_agent

if [[ -z "${MDB_CUSTOM_AGENT_URL:-}" ]]; then
  echo "static-ga agent pin is empty" >&2
  exit 1
fi

# Arguments are fixed before run_python.sh reloads the environment.
scripts/dev/run_python.sh scripts/release/pipeline.py agent \
  --build-scenario "${BUILD_SCENARIO}" \
  --version current \
  --custom-agent-url "${MDB_CUSTOM_AGENT_URL}" \
  --platform linux/amd64 \
  --no-sign
