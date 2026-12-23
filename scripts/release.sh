#!/usr/bin/env bash
# Builds a release from the present commit:
#
#   SP_REPO_URL=https://HOST SP_SIGNING_KEY=FINGERPRINT scripts/release.sh 1.2.0
#
# It runs the checks, builds the package for amd64 and arm64 and adds both to
# the signed repository, see build-repo.sh, whose variables apply. It uploads
# and pushes nothing and creates no tag; it says what to do.
#
# Must work with the bash 3.2 that ships with macOS.
set -euo pipefail

die() {
	echo "release.sh: $*" >&2
	exit 1
}

[ $# -eq 1 ] || die "usage: release.sh VERSION, for example 1.2.0 or 1.2.0-rc1"
version=$1
[[ $version =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[a-z0-9.]+)?$ ]] || die "not a version such as 1.2.0 or 1.2.0-rc1: $version"
# A pre-release sorts before its release.
debian=$(echo "$version" | tr - '~')
[[ ${SP_REPO_URL:-} == https://* ]] || die "set SP_REPO_URL to the https address where the repository is served"
[ -n "${SP_SIGNING_KEY:-}" ] || die "set SP_SIGNING_KEY to the fingerprint of the signing key"

cd "$(dirname "$0")/.."
out=${SP_REPO_DIR:-$PWD/dist/repo}
changes=$(git status --porcelain)
[ -z "$changes" ] || die "these changes are not committed:
$changes"
! git rev-parse -q --verify "refs/tags/v$version" >/dev/null || die "the tag v$version exists already"
for deb in "$out"/pool/main/s/simple-panel/simple-panel_"$debian"_*.deb; do
	[ ! -e "$deb" ] || die "$version is already in the repository; publish a higher version"
done
gpg --batch --list-secret-keys -- "$SP_SIGNING_KEY" >/dev/null || die "gpg has no secret key $SP_SIGNING_KEY"
docker info >/dev/null 2>&1 || die "Docker does not run"

make check || die "make check failed"

packages=dist/release/$version
rm -rf "$packages"
mkdir -p "$packages"
# The package ships the keys that servers accept, so a release can change them.
keyring=$packages/keyring.asc
# shellcheck disable=SC2086 # several keys are meant
gpg --batch --armor --export-options export-minimal --export "$SP_SIGNING_KEY" ${SP_EXTRA_KEYS:-} >"$keyring"
for arch in amd64 arm64; do
	make deb "ARCH=$arch" "VERSION=$debian" "OUT=$packages" "KEYRING=$keyring"
done
scripts/build-repo.sh "$packages"/simple-panel_"$debian"_*.deb

cat <<MSG

Release $version is in $out. Nothing has been uploaded or tagged.

1. Upload the packages first, then everything else, so that no server reads an
   index that names a file which is not there yet:
     rsync -a $out/pool/ USER@HOST:WEBROOT/pool/
     rsync -a $out/ USER@HOST:WEBROOT/
2. Check it on a test server, see docs/releasing.md.
3. Tag the commit:
     git tag -a v$version -m "simple-panel $version" $(git rev-parse --short HEAD)
     git push origin v$version
MSG
