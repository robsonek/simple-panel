#!/usr/bin/env bash
# Builds a release from the present commit:
#
#   SP_REPO_URL=https://HOST SP_SIGNING_KEY=FINGERPRINT scripts/release.sh 1.2.0
#
# It runs the checks, builds the package for amd64 and arm64 and adds both to
# the signed repository, see build-repo.sh, whose variables apply. It also builds
# the documentation of this version. It uploads and pushes nothing and creates no
# tag; it says what to do.
#
# All of that happens in a clone that has nothing but that commit, so it makes no
# difference what changes here meanwhile.
#
# The version must be higher than every published one.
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

cd "$(dirname "$0")/.."
# shellcheck source=scripts/lock.sh
source scripts/lock.sh
out=${SP_REPO_DIR:-dist/repo}
[[ $out == /* ]] || out=$PWD/$out
out=${out%/}
head=$(git rev-parse HEAD)
changes=$(git status --porcelain)
[ -z "$changes" ] || die "these changes are not committed:
$changes"
work=
trap 'rm -rf "$work"; unlock_repository' EXIT
# Until the end, so that what is found out about the published versions stays true.
lock_repository "$out"
! git rev-parse -q --verify "refs/tags/v$version" >/dev/null || die "the tag v$version exists already"
for deb in "$out"/pool/main/s/simple-panel/simple-panel_"$debian"_*.deb; do
	[ ! -e "$deb" ] || die "$version is already in the repository; publish a higher version"
done
packages=$PWD/dist/release/$version
work=$(mktemp -d)
git clone -q --no-checkout . "$work/source"
cd "$work/source"
git -c advice.detachedHead=false checkout -q --detach "$head"
# Refuses keys that are not named by fingerprint or that gpg does not have. This
# one file goes into the packages and, through build-repo.sh, into install.sh.
scripts/keyring.sh "$work/keyring.asc"
gpg --batch --list-secret-keys -- "$SP_SIGNING_KEY" >/dev/null || die "gpg has no secret key $SP_SIGNING_KEY"
docker info >/dev/null 2>&1 || die "Docker does not run"

# apt installs only what is higher, by the rules of dpkg.
published=()
for deb in "$out"/pool/main/s/simple-panel/simple-panel_*.deb; do
	[ -e "$deb" ] || continue
	deb=${deb##*/simple-panel_}
	published+=("${deb%_*}")
done
if [ ${#published[@]} -gt 0 ]; then
	docker run --rm -i --network none debian:13 bash -s -- "$debian" "${published[@]}" <<'CONTAINER' ||
new=$1
shift
for old; do
	dpkg --compare-versions "$new" gt "$old" || {
		echo "release.sh: $new is not higher than $old" >&2
		exit 1
	}
done
CONTAINER
		die "the version must be higher than $(printf '%s\n' "${published[@]}" | sort -u | tr '\n' ' ')which is published"
else
	echo "WARNING: there is no repository in $out; a new one is started. If you have published before," >&2
	echo "WARNING: stop (Ctrl-C) and get it back from the web host first, see docs/releasing.md." >&2
fi

# The date is field 7 of a key or subkey, in seconds. A subkey counts if it
# signs (field 12) and has not expired or been revoked (field 2).
expiring=$(gpg --batch --with-colons --show-keys "$work/keyring.asc" |
	awk -F: -v limit=$(($(date +%s) + 365 * 24 * 3600)) \
		'($1 == "pub" || $1 == "sub" && $12 ~ /s/ && $2 !~ /[er]/) && $7 != "" && $7 < limit {print $5}')
[ -z "$expiring" ] ||
	echo "WARNING: a key expires within a year: $(echo "$expiring" | tr '\n' ' ')see \"Extending the key\" in docs/releasing.md." >&2

make check || die "make check failed"

rm -rf "$packages"
mkdir -p "$packages"
# The package ships the keys that servers accept, so a release can change them.
keyring=$packages/keyring.asc
cp "$work/keyring.asc" "$keyring"
for arch in amd64 arm64; do
	make deb "ARCH=$arch" "VERSION=$debian" "OUT=$packages" "KEYRING=$keyring"
done
make docs "VERSION=$version" "OUT=$packages/docs"
SP_REPO_LOCKED=$repository_lock SP_KEYRING=$keyring SP_REPO_DIR=$out scripts/build-repo.sh "$packages"/simple-panel_"$debian"_*.deb

cat <<MSG

Release $version is in $out. Nothing has been uploaded or tagged.

1. Upload it, in the order that keeps it readable for servers; look first:
     SP_REPO_DIR=$out scripts/upload.sh --dry-run USER@HOST:WEBROOT
     SP_REPO_DIR=$out scripts/upload.sh USER@HOST:WEBROOT
2. Upload the documentation of this version in the same way:
     SP_DOCS_DIR=$packages/docs scripts/upload-docs.sh --dry-run USER@HOST:WEBROOT
     SP_DOCS_DIR=$packages/docs scripts/upload-docs.sh USER@HOST:WEBROOT
3. Check the release on a test server, see docs/releasing.md.
4. Tag the commit:
     git tag -a v$version -m "simple-panel $version" $(git rev-parse --short "$head")
     git push origin v$version
MSG
