#!/usr/bin/env bash
# Copies unixODBC (libodbc, libodbcinst for the drivers, libltdl) and their
# licenses out of the AlmaLinux 8 builder into .cache/odbc/<arch>. The cgo
# archive ships them in lib/ next to dataport-cgo, which finds them through its
# RPATH ($ORIGIN/lib), so unixODBC does not have to be installed on the host.
set -euo pipefail

arch=${1:-amd64}
image=${DATAPORT_BUILDER_IMAGE:-dataport-builder-el8-$arch}
root=$(cd "$(dirname "$0")/.." && pwd)
out=$root/.cache/odbc/$arch

if ! docker image inspect "$image" > /dev/null 2>&1; then
  docker build --platform "linux/$arch" -t "$image" "$root/ci/builder" >&2
fi

rm -rf "$out"
mkdir -p "$out/lib" "$out/licenses"

docker run --rm --platform "linux/$arch" \
  --user "$(id -u):$(id -g)" \
  -v "$out:/out" \
  "$image" sh -c '
    cp -L /usr/lib64/libodbc.so.2 /usr/lib64/libodbcinst.so.2 /usr/lib64/libltdl.so.7 /out/lib/
    cp /usr/share/doc/unixODBC/COPYING /out/licenses/unixODBC.COPYING
    cp /usr/share/licenses/libtool-ltdl/COPYING.LIB /out/licenses/libtool-ltdl.COPYING.LIB
  '
