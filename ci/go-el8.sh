#!/usr/bin/env bash
# Runs go inside the AlmaLinux 8 builder (ci/builder/Dockerfile) so the cgo
# build needs no more than glibc 2.28. GoReleaser uses it as the gobinary of the
# cgo build; it also works by hand: CGO_ENABLED=1 ./ci/go-el8.sh build ...
set -euo pipefail

arch=${GOARCH:-amd64}
image=${DATAPORT_BUILDER_IMAGE:-dataport-builder-el8-$arch}
root=$(cd "$(dirname "$0")/.." && pwd)

if ! docker image inspect "$image" > /dev/null 2>&1; then
  docker build --platform "linux/$arch" -t "$image" "$root/ci/builder" >&2
fi

modcache=$(go env GOMODCACHE)
buildcache=${DATAPORT_BUILDER_CACHE:-$root/.cache/go-build-el8-$arch}
mkdir -p "$modcache" "$buildcache"

# Forward the Go settings GoReleaser or the caller set, except the paths of
# the host toolchain.
envs=()
while IFS='=' read -r name _; do
  case $name in
    GOROOT | GOPATH | GOCACHE | GOMODCACHE | GOTOOLDIR | GOBIN | GOENV | GOTOOLCHAIN | GOFLAGS) ;;
    GO* | CGO_*) envs+=(-e "$name") ;;
  esac
done < <(env)

exec docker run --rm --platform "linux/$arch" \
  --user "$(id -u):$(id -g)" \
  -e HOME=/tmp \
  -e GOMODCACHE="$modcache" -v "$modcache:$modcache" \
  -e GOCACHE="$buildcache" -v "$buildcache:$buildcache" \
  -e GOFLAGS="-buildvcs=false ${GOFLAGS:-}" \
  "${envs[@]}" \
  -v "$PWD:$PWD" -w "$PWD" \
  "$image" go "$@"
