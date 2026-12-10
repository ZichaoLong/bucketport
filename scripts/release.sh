#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."
release=v0.1.1
output="$PWD/dist/$release"
scratch=$(mktemp -d)
trap 'rm -rf -- "$scratch"' EXIT
mkdir -p "$output"
toolchain=$(go env GOROOT)
sdk=$(go list -m -f '{{.Dir}}' github.com/huaweicloud/huaweicloud-sdk-go-obs)
xnet=$(go list -m -f '{{.Dir}}' golang.org/x/net)
xtext=$(go list -m -f '{{.Dir}}' golang.org/x/text)

for arch in amd64 arm64; do
    name="bucketport-$release-linux-$arch"
    dir="$scratch/$name"
    mkdir -p "$dir/licenses" "$dir/docs"
    CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -trimpath -buildvcs=false \
        -ldflags='-s -w -buildid=' -o "$dir/bucketport" .
    install -m 0644 README.md "$dir/"
    install -m 0644 docs/*.md "$dir/docs/"
    install -m 0644 "$toolchain/LICENSE" "$dir/licenses/Go.txt"
    install -m 0644 "$sdk/LICENSE" "$dir/licenses/Huawei-OBS-SDK.txt"
    install -m 0644 "$sdk/Open Source Software Notice.md" "$dir/licenses/Huawei-OBS-notices.md"
    install -m 0644 "$xnet/LICENSE" "$dir/licenses/Go-x-net.txt"
    install -m 0644 "$xtext/LICENSE" "$dir/licenses/Go-x-text.txt"
    tar --sort=name --mtime=@0 --owner=0 --group=0 --numeric-owner --mode='u+rwX,go+rX,go-w' \
        -C "$scratch" -cf - "$name" | gzip -n > "$scratch/$name.tar.gz"
    mv "$scratch/$name.tar.gz" "$output/"
done
(cd "$output" && sha256sum "bucketport-$release-linux-amd64.tar.gz" "bucketport-$release-linux-arm64.tar.gz" > SHA256SUMS)
