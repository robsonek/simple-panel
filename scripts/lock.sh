#!/usr/bin/env bash
# For the scripts that work with the package repository, which source this file:
#
#   lock_repository DIR   refuses if another one works with DIR, and keeps others out
#   unlock_repository     ends that; it belongs into the EXIT trap, which comes first
#
# Two builds at the same time would each add their packages to a copy of the same
# directory, and the later one would throw away what the earlier one has published.
# An upload in between would copy parts of both. macOS has no flock, so the lock is a
# directory next to DIR, which stays behind if a script is killed.
#
# Must work with the bash 3.2 that ships with macOS.

repository_lock=

lock_repository() {
	local dir=${1%.previous} lock # the previous one is replaced together with it
	mkdir -p "$(dirname "$dir")"
	lock=$(cd "$(dirname "$dir")" && pwd)/$(basename "$dir").lock
	# release.sh holds it for build-repo.sh.
	[ "${SP_REPO_LOCKED:-}" != "$lock" ] || return 0
	if ! mkdir "$lock" 2>/dev/null; then
		if [ -d "$lock" ]; then
			echo "${0##*/}: another script works with $dir. Wait until it has ended; if none runs, one was killed, so remove what it left: rmdir $lock" >&2
		else
			echo "${0##*/}: cannot create $lock" >&2
		fi
		exit 1
	fi
	repository_lock=$lock
}

unlock_repository() {
	[ -z "$repository_lock" ] || rmdir "$repository_lock"
	repository_lock=
}
