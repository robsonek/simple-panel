#!/usr/bin/env bash
# Builds the packages of a release from its tag, for amd64 and arm64:
#
#   scripts/build-packages.sh v1.2.0 [DIR]
#
# DIR is where they go, by default dist. The commit with this tag must be checked out.
#
# This is how release.sh builds them, how .github/workflows/release.yml does, and how
# everybody else can: each gets the same files, byte for byte. So whatever they depend on is
# in the commit: the version of Go in go.mod, and the public keys of the package repository.
#
# Must work with the bash 3.2 that ships with macOS.
set -euo pipefail

die() {
	echo "build-packages.sh: $*" >&2
	exit 1
}

[ $# -eq 1 ] || [ $# -eq 2 ] || die "usage: build-packages.sh TAG [DIR], for example v1.2.0"
tag=$1
out=${2:-dist}
[[ $tag =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[a-z0-9.]+)?$ ]] || die "not a tag such as v1.2.0 or v1.2.0-rc1: $tag"
cd "$(dirname "$0")/.."
# Go writes the version that it finds in the tags of the commit into the program.
tags=$(git tag --points-at HEAD 'v*')
[ "$tags" = "$tag" ] || die "the commit that is checked out must have the tag $tag and no other version, but has: ${tags:-none}"
# At GitHub, the certificate of the attestation names this commit, whatever is checked out.
[ "${GITHUB_SHA:-$(git rev-parse HEAD)}" = "$(git rev-parse HEAD)" ] || die "the commit that is checked out is not that of the run, GITHUB_SHA: $GITHUB_SHA"
changes=$(git status --porcelain)
[ -z "$changes" ] || die "these changes are not committed:
$changes"

version=$(echo "${tag#v}" | tr - '~') # a pre-release sorts before its release
for arch in amd64 arm64; do
	make deb "ARCH=$arch" "VERSION=$version" "OUT=$out" KEYRING=packaging/simple-panel-archive-keyring.asc
done
