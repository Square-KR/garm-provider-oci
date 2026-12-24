#!/usr/bin/env bash
set -euo pipefail

image=${1:-garm-oci:local}
provider=dd18cdbae57ec23ab6aa61121385abe4e64f64cd
src=$(mktemp -d)
trap 'rm -rf "$src"' EXIT
git archive "$provider" | tar -x -C "$src"
docker buildx build --platform linux/arm64 --load --network none --provenance=false \
    --label "org.opencontainers.image.revision=$provider" \
    -t "$image" -f Dockerfile.garm "$src"

docker run --rm --network none "$image" --version | grep -Fx v0.2.2
docker run --rm --network none --entrypoint /bin/garm-cli "$image" version | grep -Fx 'garm-cli: v0.2.2'

# An empty provider config must fail before any call to OCI.
if output=$(docker run --rm --network none --entrypoint /opt/garm/providers.d/garm-provider-oci \
    -e GARM_INTERFACE_VERSION=v0.1.0 -e GARM_COMMAND=ListInstances \
    -e GARM_CONTROLLER_ID=test -e GARM_POOL_ID=test -e GARM_PROVIDER_CONFIG_FILE=/dev/null \
    "$image" 2>&1); then
    echo "Provider accepted an empty config" >&2
    exit 1
fi
grep -F 'allow_on_demand is required' <<< "$output"
