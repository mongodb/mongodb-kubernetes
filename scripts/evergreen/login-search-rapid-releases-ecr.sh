#!/usr/bin/env bash

# Logs Docker into the DevProd Platforms ECR (search rapid releases and the Docker Hub cache), after
# write-devprod-platforms-ecr-aws-profile.sh has written the assumed role's credentials.

set -Eeou pipefail

source scripts/dev/set_env_context.sh

# Only kind clusters pull from this ECR. Other hosts may not run Docker (IBM uses podman).
if [[ "${CLUSTER_TYPE:-}" != "kind" ]]; then
  echo "CLUSTER_TYPE is '${CLUSTER_TYPE:-}', not kind. Skipping the DevProd Platforms ECR login."
  exit 0
fi

SEARCH_RAPID_RELEASES_REGISTRY="${SEARCH_RAPID_RELEASES_REGISTRY:-901841024863.dkr.ecr.us-east-1.amazonaws.com}"
SEARCH_RAPID_RELEASES_AWS_PROFILE="${SEARCH_RAPID_RELEASES_AWS_PROFILE:-devprod-platforms-ecr}"

aws --profile "${SEARCH_RAPID_RELEASES_AWS_PROFILE}" ecr get-login-password --region us-east-1 \
  | docker login --username AWS --password-stdin "${SEARCH_RAPID_RELEASES_REGISTRY}"
