#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."
python3 scripts/render-guide.py --check
release=v$(go run . version)
output="$PWD/dist/$release"
scratch=$(mktemp -d)
trap 'rm -rf -- "$scratch"' EXIT
mkdir -p "$output" "$scratch/licenses"
toolchain=$(go env GOROOT)
sdk=$(go list -m -f '{{.Dir}}' github.com/huaweicloud/huaweicloud-sdk-go-obs)
install -m 0644 "$toolchain/LICENSE" "$scratch/licenses/Go.txt"
install -m 0644 "$sdk/LICENSE" "$scratch/licenses/Huawei-OBS-SDK.txt"
install -m 0644 "$sdk/Open Source Software Notice.md" "$scratch/licenses/Huawei-OBS-notices.md"
for module in net sys term text; do
    source_dir=$(go list -m -f '{{.Dir}}' "golang.org/x/$module")
    install -m 0644 "$source_dir/LICENSE" "$scratch/licenses/Go-x-$module.txt"
done

install -m 0644 "$(go list -m -f '{{.Dir}}' github.com/rivo/uniseg)/LICENSE.txt" "$scratch/licenses/uniseg.txt"
for module in github.com/hanwen/go-fuse/v2 github.com/klauspost/compress go.etcd.io/bbolt; do
    source_dir=$(go list -m -f '{{.Dir}}' "$module")
    install -m 0644 "$source_dir/LICENSE" "$scratch/licenses/${module//\//-}.txt"
done

install -m 0644 "$(go list -m -f '{{.Dir}}' github.com/ulikunitz/xz)/LICENSE" "$scratch/licenses/xz.txt"
install -m 0644 "$(go list -m -f '{{.Dir}}' github.com/dsnet/compress)/LICENSE.md" "$scratch/licenses/dsnet-compress.md"

BP_RELEASE_ASSETS="$scratch/extra" go test -count=1 -run '^TestExportAssets$' .
wheel="bucketport-${release#v}-py3-none-any.whl"
cp "$scratch/extra/wheels/$wheel" "$output/"
packages=("$wheel")
for platform in linux darwin windows; do
    architectures=(amd64)
    if [[ $platform != darwin ]]; then architectures+=(arm64); fi
    for arch in "${architectures[@]}"; do
        name="bucketport-$release-$platform-$arch"
        dir="$scratch/$name"
        bin=bucketport
        if [[ $platform == windows ]]; then bin=bucketport.exe; fi
        mkdir -p "$dir/docs"
        CGO_ENABLED=0 GOOS="$platform" GOARCH="$arch" go build -trimpath -buildvcs=false \
            -ldflags='-s -w -buildid=' -o "$dir/$bin" .
        install -m 0644 README.md "$dir/"
        install -Dm644 guide/index.html "$dir/guide/index.html"
        install -m 0644 docs/*.md "$dir/docs/"
        mkdir -p "$dir/python"
        mkdir -p "$dir/python/bucketport" "$dir/examples"
        install -m 0644 python/bucketport/*.py "$dir/python/bucketport/"
        install -m 0644 examples/*.py "$dir/examples/"
        cp -R skills "$scratch/extra/." "$dir/"
        mkdir -p "$dir/benchmarks"
        install -m 0644 benchmarks/matrix.py benchmarks/README.md "$dir/benchmarks/"
        if [[ $platform == linux ]]; then cp -R deploy "$dir/"; fi
        cp -R "$scratch/licenses" "$dir/"
        if [[ $platform == windows ]]; then
            package="$name.zip"
            (cd "$scratch" && find "$name" -exec touch -d '1980-01-02 UTC' {} + &&
                find "$name" -type f | LC_ALL=C sort | TZ=UTC zip -qX "$package" -@)
        else
            package="$name.tar.gz"
            tar --sort=name --mtime=@0 --owner=0 --group=0 --numeric-owner --mode='u+rwX,go+rX,go-w' \
                -C "$scratch" -cf - "$name" | gzip -n > "$scratch/$package"
        fi
        mv "$scratch/$package" "$output/"
        packages+=("$package")
    done
done
(cd "$output" && sha256sum "${packages[@]}" > SHA256SUMS)
