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
for file in index.html docs/index.html docs/style.css; do
	[ -s "$docs/$file" ] || die "no documentation in $docs; build it with: make docs VERSION=1.2.0"
done

echo "Uploading the documentation..."
rsync "$flags" --checksum --delete "$docs/docs/" "$destination/docs/" ||
	die "uploading the pages failed; some may be there already; run this again"
rsync "$flags" --checksum "$docs/index.html" "$destination/" ||
	die "uploading index.html failed; the pages are there; run this again"
