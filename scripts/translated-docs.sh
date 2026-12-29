#!/usr/bin/env bash
# For whoever translates the documentation: what a language lacks, what is wrong with its pages, and what has changed in English since
# they were made. See docs/translating.md. "make translated-docs" runs it:
#
#   TAG=de [DONE="php sites"] scripts/translated-docs.sh
#
# TAG   the language
# DONE  the pages that fit the present English ones, which is then noted, or "all" that are not noted yet
#
# Must work with the bash 3.2 that ships with macOS.
set -euo pipefail

cd "$(dirname "$0")/.."
[ -n "${TAG:-}" ] || { echo "usage: make translated-docs TAG=de [DONE=\"php sites\"]" >&2; exit 2; }

status=0
go run ./internal/docs/translate -done "${DONE:-}" "$TAG" || status=$?
behind=$(go run ./internal/docs/translate -behind "$TAG" 2>/dev/null) || exit 1 # it has said why above
while read -r id file; do
	[ -n "$id" ] || continue
	echo
	echo "What has changed in docs/$file since docs/$TAG/$file was made: [-words that are gone-] {+new ones+}"
	if git cat-file -e "$id" 2>/dev/null; then
		git --no-pager diff --no-ext-diff --word-diff=plain --unified=0 "$id" "docs/$file" | sed '1,/^+++/d'
	else
		echo "This clone does not have the earlier page. Read all of docs/$file, or get its whole history with: git fetch --unshallow"
	fi
done <<<"$behind"
exit "$status"
