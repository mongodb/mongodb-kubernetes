#!/usr/bin/env bash
# Devcontainer feature: mongosh
#
# The connectivity e2e tests run mongosh. This installs the binary the tests
# image does, from the same tarballs.

set -euo pipefail

VERSION="${VERSION:-2.3.8}"

case "$(uname -m)" in
    x86_64 | amd64) ARCH="x64" ;;
    aarch64 | arm64) ARCH="arm64" ;;
    *)
        echo "mongosh feature: unsupported architecture $(uname -m)" >&2
        exit 1
        ;;
esac

WORK="$(mktemp -d)"
trap 'rm -rf "${WORK}"' EXIT

echo "mongosh feature: installing mongosh ${VERSION} (${ARCH})..."
curl -fsSL "https://downloads.mongodb.com/compass/mongosh-${VERSION}-linux-${ARCH}.tgz" -o "${WORK}/mongosh.tgz"
tar xzf "${WORK}/mongosh.tgz" -C "${WORK}"
install -m 755 "${WORK}/mongosh-${VERSION}-linux-${ARCH}/bin/mongosh" /usr/local/bin/mongosh

echo "mongosh feature: $(mongosh --version)"
