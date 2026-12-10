#!/bin/bash

# Send the container's kubeconfig to the in-container k8s-proxy, which resolves *.svc.cluster.local from it.
# post-start.sh runs it on every container start, and wt-ctl when it rewrites the kubeconfig of a running container.
# Best effort: the proxy may not be up yet.

set -euo pipefail

container_kubeconfig=/workspace/.generated/current.devc.kubeconfig
if [[ -s "${container_kubeconfig}" ]]; then
  curl --max-time 5 -fsS -X PATCH \
    -H 'Content-Type: application/yaml' \
    --data-binary @"${container_kubeconfig}" \
    "http://k8s-proxy:80/kubeconfig" \
    && echo "registered with in-container k8s-proxy on k8s-proxy:80" \
    || echo "in-container k8s-proxy not reachable on k8s-proxy:80; skipping registration"
else
  echo "no .generated/current.devc.kubeconfig yet; skipping in-container k8s-proxy registration"
fi
