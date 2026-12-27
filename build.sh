#!/bin/bash

set -euo pipefail

export CGO_ENABLED=0
PKG=duck2api

targets=(
    "windows/amd64"
    "linux/amd64"
    "darwin/amd64"
    "windows/386"
    "linux/386"
    "darwin/arm64"
    "linux/arm"
    "linux/arm64"
    "linux/s390x"
)

upxPath=$(command -v upx || true)

for target in "${targets[@]}"; do
    GOOS=${target%/*}
    GOARCH=${target#*/}
    outputDir="bin/${GOOS}_${GOARCH}"
    outputFile="${outputDir}/${PKG}"
    archiveName="${PKG}-${GOOS}-${GOARCH}.tar.gz"
    mkdir -p "$outputDir"
    GOOS=$GOOS GOARCH=$GOARCH go build -mod=readonly -tags=nomsgpack -trimpath -ldflags="-s -w" -o "$outputFile" .
    if [[ -n "$upxPath" && "$GOOS" != darwin ]]; then
        "$upxPath" -9 "$outputFile"
    fi
    # Archive the binary
    if [ "$GOOS" = "windows" ]; then
        zip -j "${outputDir}/${PKG}-${GOOS}-${GOARCH}.zip" "${outputFile}"
    else
        tar -C "${outputDir}" -czf "${outputDir}/${archiveName}" "${PKG}"
    fi
done
