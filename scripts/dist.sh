#!/bin/sh
# Build release archives for every supported platform into dist/:
#   ramen_<os>_<arch>.tar.gz  (ramen, LICENSE, README.md)
#   SHA256SUMS
# Asset names carry no version so /releases/latest/download/<name> is stable
# for install.sh. Usage: scripts/dist.sh [version]   (default: git describe)
set -eu

cd "$(dirname "$0")/.."
version=${1:-$(git describe --tags --always --dirty 2>/dev/null || echo dev)}
targets="darwin/arm64 darwin/amd64 linux/arm64 linux/amd64"

rm -rf dist
mkdir -p dist/stage

for target in $targets; do
  os=${target%/*}
  arch=${target#*/}
  name="ramen_${os}_${arch}"
  stage="dist/stage/$name"
  mkdir -p "$stage"
  echo "building $name ($version)"
  CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath \
    -ldflags="-s -w -X main.version=$version" -o "$stage/ramen" ./cmd/ramen
  cp LICENSE README.md "$stage/"
  COPYFILE_DISABLE=1 tar -czf "dist/$name.tar.gz" -C "$stage" ramen LICENSE README.md
done
rm -rf dist/stage

cd dist
if command -v sha256sum >/dev/null 2>&1; then
  sha256sum ramen_*.tar.gz > SHA256SUMS
else
  shasum -a 256 ramen_*.tar.gz > SHA256SUMS
fi
cat SHA256SUMS
