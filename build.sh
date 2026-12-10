#!/bin/sh
# Builds techo5-eq for the devices: static, no cgo.
#   bin/techo5-eq-arm    32-bit ARM (GOARM=7): every Echo Show build, the Show 5 included
#   bin/techo5-eq-arm64  64-bit ARM: the boards with a 64-bit kernel (Show 8 2nd gen, Skylight)
#   bin/addon.json                the manifest TECHO5's add-on manager installs it by: addon.json, as it is
#   bin/addon-dot.json            the same without the screen capability, for the Echo Dots and the Echo
#                                 2nd gen, which have no screen (#927): the catalog lists it for the dot only
# VERSION=v1.2.3 ./build.sh (the release tag) checks that addon.json says the same version.
set -eu
cd "$(dirname "$0")"
version=${VERSION:-$(git describe --tags --always --dirty 2>/dev/null || echo dev)}
manifest_version=$(sed -n 's/^[[:space:]]*"version":[[:space:]]*"\([^"]*\)".*/\1/p' addon.json)
if [ -n "${VERSION:-}" ] && [ "${VERSION#v}" != "$manifest_version" ]; then
	echo "build.sh: addon.json says version $manifest_version, not ${VERSION#v}: update it in the release's commit" >&2
	exit 1
fi
dot_version=$(sed -n 's/^[[:space:]]*"version":[[:space:]]*"\([^"]*\)".*/\1/p' addon-dot.json)
[ "$dot_version" = "$manifest_version" ] || { echo "build.sh: addon-dot.json says version $dot_version, addon.json $manifest_version" >&2; exit 1; }
! grep -q '"screen"' addon-dot.json || { echo "build.sh: addon-dot.json must not ask for the screen" >&2; exit 1; }
ldflags="-s -w"
mkdir -p bin
export CGO_ENABLED=0 GOOS=linux
GOARCH=arm GOARM=7 nice -n 10 go build -trimpath -ldflags "$ldflags" -o bin/techo5-eq-arm .
GOARCH=arm64 nice -n 10 go build -trimpath -ldflags "$ldflags" -o bin/techo5-eq-arm64 .
cp addon.json bin/addon.json
cp addon-dot.json bin/addon-dot.json
(cd bin && sha256sum techo5-eq-arm techo5-eq-arm64 addon.json addon-dot.json > SHA256SUMS)
echo "built $version:"
ls -l bin/techo5-eq-arm bin/techo5-eq-arm64 bin/addon.json bin/addon-dot.json
