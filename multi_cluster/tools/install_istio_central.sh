#!/usr/bin/env bash

set -eux

export VERSION=${VERSION:-1.30.8}
# Copy new images to the mirror on a version bump, see install_istio.sh.
export ISTIO_HUB=${ISTIO_HUB:-268558157000.dkr.ecr.eu-west-1.amazonaws.com/docker-hub-mirrors/istio}

export CTX_CLUSTER=${CTX_CLUSTER:-e2e.operator.mongokubernetes.com}

source multi_cluster/tools/download_istio.sh
cd "istio-${VERSION}"

bin/istioctl uninstall --context="${CTX_CLUSTER}" --purge --skip-confirmation
bin/istioctl install --context="${CTX_CLUSTER}" --set hub="${ISTIO_HUB}" --set components.cni.enabled=true --set profile=default --set meshConfig.outboundTrafficPolicy.mode=REGISTRY_ONLY --set values.pilot.env.ENABLE_NATIVE_SIDECARS=false --skip-confirmation
