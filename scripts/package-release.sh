#!/usr/bin/env bash
set -euo pipefail

if [[ $# -ne 2 ]]; then
	echo "usage: $0 VERSION OUTPUT_DIRECTORY" >&2
	exit 2
fi

version=$1
output=$2
if [[ ! $version =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$ ]]; then
	echo "release version must be a semantic version" >&2
	exit 1
fi

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
cd "$root"
tag="v$version"
if [[ $(git cat-file -t "refs/tags/$tag") != commit ]]; then
	echo "release tag $tag must be a lightweight tag" >&2
	exit 1
fi
if [[ $(git rev-parse "refs/tags/$tag^{commit}") != "$(git rev-parse HEAD)" ]]; then
	echo "release tag $tag must point to HEAD" >&2
	exit 1
fi

if [[ -e $output && -n $(find "$output" -mindepth 1 -maxdepth 1 -print -quit) ]]; then
	echo "release output directory must be empty: $output" >&2
	exit 1
fi
mkdir -p "$output"
output=$(cd "$output" && pwd)

go_bin=${RELEASE_GO_PATH:-go}
if [[ $("$go_bin" env GOVERSION) != go1.27.5 ]]; then
	echo "release builds require Go 1.27.5" >&2
	exit 1
fi

goos=$("$go_bin" env GOOS)
goarch=$("$go_bin" env GOARCH)
case "${goos}_${goarch}" in
	darwin_arm64 | linux_amd64 | linux_arm64) ;;
	*)
		echo "unsupported release target: ${goos}_${goarch}" >&2
		exit 1
		;;
esac

archive="work_${version}_${goos}_${goarch}.tar.gz"

tmpdir=$(mktemp -d)
trap 'rm -rf "$tmpdir"' EXIT
stage="$tmpdir/archive"
mkdir -p "$stage/docs/images"

CGO_ENABLED=0 GOFLAGS=-mod=readonly "$go_bin" build \
	-buildvcs=false \
	-trimpath \
	-ldflags="-s -w -X main.version=$version" \
	-o "$stage/work" \
	.

install -m 0644 LICENSE "$stage/LICENSE"
install -m 0644 README.md "$stage/README.md"
install -m 0644 \
	docs/images/debian13-mise.Containerfile \
	"$stage/docs/images/debian13-mise.Containerfile"
chmod 0755 "$stage/work"
TZ=UTC touch -t 197001010000 \
	"$stage/LICENSE" \
	"$stage/README.md" \
	"$stage/docs/images/debian13-mise.Containerfile" \
	"$stage/work"

if [[ $(uname -s) == Darwin ]]; then
	(
		cd "$stage"
		COPYFILE_DISABLE=1 /usr/bin/tar \
			--format=ustar \
			--uid 0 \
			--gid 0 \
			--uname root \
			--gname root \
			-cf - \
			LICENSE \
			README.md \
			docs/images/debian13-mise.Containerfile \
			work
	) | /usr/bin/gzip -n >"$output/$archive"
else
	(
		cd "$stage"
		tar \
			--format=ustar \
			--sort=name \
			--mtime='UTC 1970-01-01' \
			--owner=0 \
			--group=0 \
			--numeric-owner \
			-cf - \
			LICENSE \
			README.md \
			docs/images/debian13-mise.Containerfile \
			work
	) | gzip -n >"$output/$archive"
fi

echo "$output/$archive"
