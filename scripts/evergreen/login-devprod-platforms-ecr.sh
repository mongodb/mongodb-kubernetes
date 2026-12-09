#!/usr/bin/env bash

# Logs Docker into the DevProd Platforms ECR, after
# write-devprod-platforms-ecr-aws-profile.sh has written the assumed role's credentials.

set -Eeou pipefail

DEVPROD_PLATFORMS_ECR_REGISTRY="${DEVPROD_PLATFORMS_ECR_REGISTRY:-901841024863.dkr.ecr.us-east-1.amazonaws.com}"
DEVPROD_PLATFORMS_ECR_AWS_PROFILE="${DEVPROD_PLATFORMS_ECR_AWS_PROFILE:-devprod-platforms-ecr}"

aws --profile "${DEVPROD_PLATFORMS_ECR_AWS_PROFILE}" ecr get-login-password --region us-east-1 \
  | docker login --username AWS --password-stdin "${DEVPROD_PLATFORMS_ECR_REGISTRY}"
