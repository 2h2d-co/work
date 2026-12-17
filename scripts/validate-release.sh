#!/usr/bin/env bash
set -euo pipefail

if [[ $# -ne 2 ]]; then
	echo "usage: $0 VERSION RELEASE_DIRECTORY" >&2
	exit 2
fi

version=$1
release_dir=$2
if [[ ! $version =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z-]+(\.[0-9A-Za-z-]+)*)?$ ]]; then
	echo "release version must be a semantic version" >&2
	exit 1
fi
if [[ ! -d $release_dir ]]; then
	echo "release directory does not exist: $release_dir" >&2
	exit 1
fi
release_dir=$(cd "$release_dir" && pwd)

sha256_cmd() {
	if command -v shasum >/dev/null 2>&1; then
		shasum -a 256 "$@"
	else
		sha256sum "$@"
	fi
}

archives=(
	"work_${version}_darwin_arm64.tar.gz"
	"work_${version}_linux_amd64.tar.gz"
	"work_${version}_linux_arm64.tar.gz"
)

expected_files=$(printf '%s\n' \
	"checksums.txt" \
	"release-manifest.sha256" \
	"${archives[@]}" | LC_ALL=C sort)
actual_files=$(find "$release_dir" -maxdepth 1 -type f -print |
	sed "s|^$release_dir/||" |
	LC_ALL=C sort)
if [[ $actual_files != "$expected_files" ]]; then
	echo "release directory contains unexpected files" >&2
	diff -u <(printf '%s\n' "$expected_files") <(printf '%s\n' "$actual_files") >&2 || true
	exit 1
fi

manifest_files=$(awk '{print $2}' "$release_dir/release-manifest.sha256")
expected_manifest_files=$(printf '%s\n' "checksums.txt" "${archives[@]}")
if [[ $manifest_files != "$expected_manifest_files" ]]; then
	echo "release manifest does not contain the exact expected assets" >&2
	exit 1
fi
(
	cd "$release_dir"
	sha256_cmd -c release-manifest.sha256 >&2
)

tmpdir=$(mktemp -d)
trap 'rm -rf "$tmpdir"' EXIT
(
	cd "$release_dir"
	sha256_cmd "${archives[@]}"
) >"$tmpdir/expected-checksums.txt"
if ! cmp "$tmpdir/expected-checksums.txt" "$release_dir/checksums.txt"; then
	echo "checksums.txt does not match the release archives" >&2
	exit 1
fi

expected_archive_files=$(printf '%s\n' \
	"LICENSE" \
	"README.md" \
	"docs/images/debian13-mise.Containerfile" \
	"work")

validate_archive_members() {
	local archive_path=$1
	local raw_list
	raw_list=$(tar -tzf "$archive_path")
	local member_count
	member_count=$(printf '%s\n' "$raw_list" | wc -l | tr -d ' ')
	if [[ $member_count != "4" ]]; then
		echo "$archive_path must contain exactly 4 archive members (got $member_count)" >&2
		exit 1
	fi
	local sorted_list
	sorted_list=$(printf '%s\n' "$raw_list" | LC_ALL=C sort)
	if [[ $sorted_list != "$expected_archive_files" ]]; then
		echo "$archive_path contains unexpected files" >&2
		exit 1
	fi
	if ! tar -tvzf "$archive_path" | LC_ALL=C awk '
		{
			count++
			if ($0 ~ / -> / || $0 ~ / link to /) {
				printf("reject link member: %s\n", $0) > "/dev/stderr"
				exit 1
			}
			mode = $1
			name = $NF
			if (name == "work") {
				if (mode !~ /^-[r-][w-]x[r-]-[x-][r-]-[x-]$/) {
					printf("work binary must be a regular executable file: %s\n", $0) > "/dev/stderr"
					exit 1
				}
			} else if (name == "LICENSE" || name == "README.md" || name == "docs/images/debian13-mise.Containerfile") {
				if (mode !~ /^-[r-][w-]-[r-]--[r-]--$/) {
					printf("doc file must be a regular non-executable file: %s\n", $0) > "/dev/stderr"
					exit 1
				}
			} else {
				printf("unexpected archive member: %s\n", $0) > "/dev/stderr"
				exit 1
			}
			if (seen[name]++) {
				printf("duplicate archive member: %s\n", name) > "/dev/stderr"
				exit 1
			}
		}
		END {
			if (count != 4 || seen["work"] != 1 || seen["LICENSE"] != 1 || seen["README.md"] != 1 || seen["docs/images/debian13-mise.Containerfile"] != 1) {
				printf("archive member verification failed (count=%d)\n", count) > "/dev/stderr"
				exit 1
			}
		}
	'; then
		echo "$archive_path failed member type/mode verification" >&2
		exit 1
	fi
}

for archive in "${archives[@]}"; do
	validate_archive_members "$release_dir/$archive"
done

sha256_cmd "$release_dir/release-manifest.sha256" | awk '{print $1}'
