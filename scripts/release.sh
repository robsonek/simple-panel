#!/usr/bin/env bash
# Builds a release from the present commit, which must have its tag:
#
#   SP_REPO_URL=https://HOST SP_SIGNING_KEY=FINGERPRINT scripts/release.sh 1.2.0
#
# It builds the package for amd64 and arm64, compares both with what GitHub has built
# from the tag, runs the checks and adds the packages to the signed repository, see
# build-repo.sh, whose variables apply. It also builds the documentation of this
# version. It uploads and pushes nothing; it says what to do.
#
# --without-github, before the version, leaves out the comparison
# SP_GITHUB_REPO    see github-build.sh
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

usage="usage: release.sh [--without-github] VERSION, for example 1.2.0 or 1.2.0-rc1"
github=yes
if [ "${1:-}" = --without-github ]; then
	github=
	shift
fi
[ $# -eq 1 ] || die "$usage"
version=$1
[[ $version != -* ]] || die "$usage"
tag=v$version
[[ $version =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[a-z0-9.]+)?$ ]] || die "not a version such as 1.2.0 or 1.2.0-rc1: $version"
# A pre-release sorts before its release.
debian=$(echo "$version" | tr - '~')
[[ ${SP_REPO_URL:-} == https://* ]] || die "set SP_REPO_URL to the https address where the repository is served"

# What the checks before the signature need as well, which come after the build.
gpg --version >/dev/null 2>&1 || die "GnuPG is missing: brew install gnupg"
docker info >/dev/null 2>&1 || die "Docker does not run. Start it, and try again"
limactl --version >/dev/null 2>&1 || die "Lima is missing: brew install lima"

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
for deb in "$out"/pool/main/s/simple-panel/simple-panel_"$debian"_*.deb; do
	[ ! -e "$deb" ] || die "$version is already in the repository; publish a higher version"
done
tagged=$(git rev-parse -q --verify "refs/tags/$tag^{commit}") || die "a release begins with its tag:
  git tag -a $tag -m \"simple-panel $version\" $(git rev-parse --short "$head")
  git push origin $tag"
[ "$tagged" = "$head" ] || die "$tag is another commit than the one that is checked out: $tagged. Tags of others arrive with git pull as well, so find out who has made it before you check it out."
checkout=$PWD
packages=$checkout/dist/release/$version
unchecked="WARNING: this release was not compared with a build of GitHub, so nobody can check where its packages come from."
[ -n "$github" ] || echo "$unchecked" >&2
repo=${SP_GITHUB_REPO:-robsonek/simple-panel}
if [ -n "$github" ] && [ -n "${SP_GITHUB_REPO:-}" ]; then
	origin=$(git config remote.origin.url || true)
	origin=$(echo "$origin" | sed -e 's#^\(.*[@/]\)\{0,1\}github\.com[:/]##' -e 's#/$##' -e 's#\.git$##' | tr '[:upper:]' '[:lower:]')
	[ "$origin" = "$(echo "$repo" | tr '[:upper:]' '[:lower:]')" ] ||
		echo "WARNING: SP_GITHUB_REPO is set, so this release is compared with $repo, which is not the origin of this clone. Is that right?" >&2
fi
work=$(mktemp -d)
git clone -q --no-checkout . "$work/source"
cd "$work/source"
git -c advice.detachedHead=false checkout -q --detach "$head"
# Refuses keys that are not named by fingerprint or that gpg does not have. This
# one file goes into the packages and, through build-repo.sh, into install.sh.
scripts/keyring.sh "$work/keyring.asc"
gpg --batch --list-secret-keys -- "$SP_SIGNING_KEY" >/dev/null || die "gpg has no secret key $SP_SIGNING_KEY"
# GitHub has only the source, and a server learns a new key or date only from the package.
source_keyring=packaging/simple-panel-archive-keyring.asc
cmp -s "$work/keyring.asc" "$source_keyring" || die "$source_keyring is not what gpg has of the keys in SP_SIGNING_KEY and SP_EXTRA_KEYS. Write it, commit it, and move the tag if it is not pushed yet, or take the next version:
  scripts/keyring.sh $source_keyring"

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

# guests TARGET... runs targets of the Makefile that start virtual machines. The tests there sign with
# keys of their own, so no setting of this release may reach them.
guests() (
	# shellcheck disable=SC2086 # one argument for each variable
	unset ${!SP_*}
	SP_VM_OUT=$packages/vm SP_VM_NEWEST=$newest make "$@"
)

# One of the tests upgrades a server from the newest release that servers have. A version whose tag is there,
# but which was given up, is in no repository.
newest=
for old in ${published[@]+"${published[@]}"}; do
	[[ $old == *~* ]] || newest=$newest$old$'\n'
done
newest=$(printf %s "$newest" | sort -t. -k1,1n -k2,2n -k3,3n | tail -n 1)
if [ -n "$newest" ]; then
	git rev-parse -q --verify "refs/tags/v$newest^{commit}" >/dev/null ||
		die "the newest release in $out is $newest, and its tag v$newest is not here. The tests build that version from it. Get it with: git fetch --tags"
else
	newest=$(test/vm/run.sh newest)
fi
if [ -z "$newest" ]; then
	newest=none
	echo "WARNING: there is no earlier release here, so no upgrade is tried. If there is one, stop (Ctrl-C) and get its tag first: git fetch --tags" >&2
fi

# What earlier runs have downloaded for the tests is kept. run.sh compares its digest.
mkdir -p "$checkout/dist/versitygw" dist
ln -s "$checkout/dist/versitygw" dist/versitygw
# This makes the machines that the tests clone, if they are missing.
guests vm-base-web || die "the virtual machines for the checks before the signature are not ready. What to do is above. Nothing was built or signed."

[ -z "$github" ] || scripts/github-build.sh "$tag" "$head" "$work/github" || die "nothing was built or signed"

rm -rf "$packages"
mkdir -p "$packages"
# The package ships the keys that servers accept, so a release can change them.
keyring=$packages/keyring.asc
cp "$work/keyring.asc" "$keyring"
scripts/build-packages.sh "$tag" "$packages"
if [ -n "$github" ]; then
	for arch in amd64 arm64; do
		deb=simple-panel_${debian}_$arch.deb
		cmp "$packages/$deb" "$work/github/$deb" || {
			cp -R "$work/github" "$packages/github"
			die "GitHub has built another $deb from the same commit. Nothing was signed. Do not publish this version before you know why, and then take the next one. That of GitHub is in $packages/github."
		}
	done
	echo "The packages are the same as those that GitHub has built in $repo."
fi
make check || die "make check failed"
guests vm-release-security JOBS=2 || {
	logs=
	[ ! -d "$packages/vm" ] || logs=" The logs are in $packages/vm until this version is built again."
	die "make vm-release-security failed. Nothing was signed.$logs See \"Security checks before signing\" in docs/releasing.md."
}
rmdir "$packages/vm" 2>/dev/null || true
make docs "VERSION=$version" "OUT=$packages/docs" DEMO_LANGUAGE=en
SP_REPO_LOCKED=$repository_lock SP_KEYRING=$keyring SP_REPO_DIR=$out scripts/build-repo.sh "$packages"/simple-panel_"$debian"_*.deb

cat <<MSG

Release $version is in $out. Nothing has been uploaded.

1. Upload it, in the order that keeps it readable for servers; look first:
     SP_REPO_DIR=$out scripts/upload.sh --dry-run USER@HOST:WEBROOT
     SP_REPO_DIR=$out scripts/upload.sh USER@HOST:WEBROOT
2. Upload the documentation of this version in the same way:
     SP_DOCS_DIR=$packages/docs scripts/upload-docs.sh --dry-run USER@HOST:WEBROOT
     SP_DOCS_DIR=$packages/docs scripts/upload-docs.sh USER@HOST:WEBROOT
3. Check the release on a test server, see docs/releasing.md.
MSG
[ -n "$github" ] || echo "$unchecked" >&2
