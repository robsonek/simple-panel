#!/usr/bin/env bash
# Uploads the repository with rsync, in an order in which a server can read it
# at every moment:
#
#   scripts/upload.sh [--dry-run] DESTINATION
#
# DESTINATION  USER@HOST:WEBROOT, or a local directory
# --dry-run    only lists what would be copied
# SP_REPO_DIR  the repository, by default dist/repo
#
# 1. the packages, 2. the indexes, next to the old ones, 3. the Release files,
# which name them, 4. install.sh and the keyring. Nothing on the server is deleted.
#
# The installer comes last, because after a change of the signing key it only accepts
# the new one. The previous installer accepts both, see docs/releasing.md.
#
# Must work with the bash 3.2 that ships with macOS.
set -euo pipefail

die() {
	echo "upload.sh: $*" >&2
	exit 1
}

usage="usage: upload.sh [--dry-run] DESTINATION (USER@HOST:WEBROOT or a directory)"
flags=-a
if [ "${1:-}" = --dry-run ]; then
	flags=-anv
	shift
fi
[ $# -eq 1 ] || die "$usage"
destination=${1%/}
case $destination in
'' | -* | *:) die "$usage" ;; # "host:" would be the root of its file system
esac
repo=${SP_REPO_DIR:-$(cd "$(dirname "$0")/.." && pwd)/dist/repo}
repo=${repo%/}
# shellcheck source=scripts/lock.sh
source "$(dirname "$0")/lock.sh"
trap unlock_repository EXIT
[ -f "$repo/dists/stable/InRelease" ] || die "no repository in $repo; build it with scripts/release.sh"
# A build replaces the directory.
lock_repository "$repo"

# send WHAT STATE PATTERN... copies the files that match, and their directories. They
# are compared by content: the indexes and Release files often keep their size. STATE
# is what servers see if this fails.
send() {
	local what=$1 state=$2 pattern
	shift 2
	local include=()
	for pattern in "$@"; do
		include+=("--include=$pattern")
	done
	echo "Uploading $what..."
	rsync "$flags" --checksum "${include[@]}" '--exclude=*' "$repo/" "$destination/" ||
		die "uploading $what failed; $state; run this again"
}

before="servers still see the previous release"
send "the packages" "$before" '/pool/' '/pool/**'
send "the indexes" "$before" '/dists/' '/dists/stable/' '/dists/stable/main/' '/dists/stable/main/**'
send "the Release files" "servers see the previous release or the new one" '/dists/' '/dists/stable/' \
	'/dists/stable/InRelease' '/dists/stable/Release' '/dists/stable/Release.gpg'
send "the installer" "servers see the new release, but the previous installer" \
	'/install.sh' '/simple-panel-archive-keyring.asc'
