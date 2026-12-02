#!/usr/bin/env bash
# Build goneko binaries into dist/ (not tracked by git).
#
#   scripts/build.sh                       # all platforms below
#   scripts/build.sh linux/amd64 linux/arm64   # just these
#
# Binaries are static (CGO_ENABLED=0), so each one runs on its own. Go
# records the commit they were built from: `go version -m dist/<binary>`
# shows it (vcs.revision, and vcs.modified=true if the tree had uncommitted
# changes).

set -euo pipefail
cd "$(dirname "$0")/.."

targets=("$@")
if [ ${#targets[@]} -eq 0 ]; then
	targets=(linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64)
fi

# The nearest tag plus commits since, e.g. v1.2.0-3-gabc1234 (-dirty with
# uncommitted changes); just the commit if there are no tags yet.
version=$(git describe --tags --always --dirty)
echo "version $version"

rm -rf dist
mkdir -p dist

for target in "${targets[@]}"; do
	os=${target%/*}
	arch=${target#*/}
	out="dist/goneko_${os}_${arch}"
	[ "$os" = windows ] && out+=".exe"
	echo "building $out"
	CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath -ldflags="-s -w -X main.version=$version" -o "$out" .
done

(cd dist && sha256sum goneko_* >SHA256SUMS)
echo
ls -lh dist
