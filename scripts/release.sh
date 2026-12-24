#!/bin/sh
# Builds the four files of a release into dist/ and prints what internal/agentapi/release.go of the
# Taskonimo repository needs. Usage: scripts/release.sh 1.2.3
set -eu
version=${1:?usage: scripts/release.sh VERSION}
cd "$(dirname "$0")/.."
rm -rf dist && mkdir dist
for target in darwin-arm64 darwin-amd64 linux-arm64 linux-amd64; do
	CGO_ENABLED=0 GOOS=${target%-*} GOARCH=${target#*-} go build -trimpath \
		-ldflags "-s -w -X github.com/Taskonimo/taskonimo-agent/internal/helper.Version=$version" \
		-o "dist/taskonimo-agent-$target" .
done
echo "version: \"$version\", sums: map[string]string{"
for f in dist/*; do
	if command -v sha256sum >/dev/null; then sum=$(sha256sum "$f"); else sum=$(shasum -a 256 "$f"); fi
	echo "	\"${f#dist/taskonimo-agent-}\": \"${sum%% *}\","
done
echo "}"
