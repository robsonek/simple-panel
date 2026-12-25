#!/usr/bin/env bash
# Uploads the documentation, which "make docs" has built, next to the repository:
#
#   scripts/upload-docs.sh [--dry-run] DESTINATION
#
# DESTINATION  USER@HOST:WEBROOT, or a local directory, the same as for upload.sh
# --dry-run    only lists what would be copied and deleted
# SP_DOCS_DIR  the documentation, by default dist/docs
#
# DESTINATION/docs/ becomes a copy of what was built: a page that is gone by now is deleted there,
# and so is everything else in that directory. Outside of it, only index.html is written.
#
# So it only goes to where the package repository is, which upload.sh puts there first, and only
# replaces a docs/ that is empty or has the file .simple-panel-docs, which every documentation has
# that "make docs" has built.
#
# Must work with the bash 3.2 that ships with macOS.
set -euo pipefail

die() {
	echo "upload-docs.sh: $*" >&2
	exit 1
}

usage="usage: upload-docs.sh [--dry-run] DESTINATION (USER@HOST:WEBROOT or a directory)"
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
docs=${SP_DOCS_DIR:-$(cd "$(dirname "$0")/.." && pwd)/dist/docs}
docs=${docs%/}
# An empty directory would delete everything there.
marker=.simple-panel-docs
for file in index.html docs/index.html "docs/$marker"; do
	[ -s "$docs/$file" ] || die "no documentation in $docs; build it with: make docs VERSION=1.2.0"
done

# list DIRECTORY prints what is in a directory there, one entry in a line: the first letter of its
# mode, such as d for a directory, and its name. It fails unless it is sure of that: the directory
# itself is in every list of rsync, so without it this is no list, or one that nobody can read here.
list() {
	local entries
	entries=$(rsync --list-only "$1/") || die "$1 cannot be read; nothing was changed"
	entries=$(sed -n 's/^\(.\).*[0-9][0-9]:[0-9][0-9]:[0-9][0-9] /\1 /p' <<<"$entries")
	grep -qx 'd \.' <<<"$entries" || die "what is in $1 cannot be told; nothing was changed"
	echo "$entries"
}

present=$(list "$destination")
grep -qx 'd dists' <<<"$present" ||
	die "there is no package repository in $destination, so this is not the place; upload that first, with upload.sh"
! grep -qx -- '- go.mod' <<<"$present" || die "$destination has the source code of a program; nothing was changed"
if grep -qx 'd docs' <<<"$present"; then
	# Not in a pipe: a list that fails must end the script, and not look like an empty directory.
	present=$(list "$destination/docs")
	[ "$present" = "d ." ] || grep -qx -- "- $marker" <<<"$present" ||
		die "$destination/docs has something else than this documentation, which would be deleted; nothing was changed. If it can go, delete it yourself first"
elif grep -q '^. docs\( -> .*\)\{0,1\}$' <<<"$present"; then
	die "$destination/docs is no directory; nothing was changed"
fi

echo "Uploading the documentation..."
rsync "$flags" --checksum --delete "$docs/docs/" "$destination/docs/" ||
	die "uploading the pages failed; some may be there already; run this again"
rsync "$flags" --checksum "$docs/index.html" "$destination/" ||
	die "uploading index.html failed; the pages are there; run this again"
