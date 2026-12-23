#!/usr/bin/env bash
# Runs the tests of this directory inside disposable Debian 13 VMs.
#
#   run.sh base   create the base VM if it is missing and leave it stopped
#   run.sh test   run each test named in $RUN in its own clone of the base VM
#
# RUN   space-separated test names, each passed to -test.run
# JOBS  how many clones to run at once: 1 (default) or 2
#
# The clone gets cmd/simple-panel as /usr/bin/simple-panel; tests run as root.
# A clone is deleted when its test passes and kept when it fails. This script
# never deletes any instance other than the sp-test-* clones it created.
#
# Must work with the bash 3.2 that ships with macOS.
set -euo pipefail

base=sp-base
dir=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$dir/../.." && pwd)
lima_home=${LIMA_HOME:-$HOME/.lima}
# The marker lives in the instance directory, so deleting the VM removes it.
marker=$lima_home/$base/sp-ready
# Lima ignores entries of its home directory that start with "_".
lock=$lima_home/_$base.lock

die() {
	echo "run.sh: $*" >&2
	exit 1
}

# lima runs limactl non-interactively.
lima() {
	limactl --tty=false "$@"
}

config_hash() {
	shasum -a 256 "$dir/lima.yaml" | cut -d' ' -f1
}

base_exists() {
	grep -qx "$base" <<<"$(lima list -q 2>/dev/null)"
}

# The marker is written only after the VM was created and stopped, and records
# the lima.yaml it was created from.
base_ready() {
	base_exists && [ -f "$marker" ] && [ "$(cat "$marker")" = "$(config_hash)" ]
}

stop_base() {
	if [ "$(lima list --format '{{.Status}}' "$base")" != Stopped ]; then
		echo "Stopping $base..."
		lima stop "$base"
	fi
}

create_base() {
	local hash recreate="limactl delete -f $base && make vm-base"
	if base_exists; then
		[ -f "$marker" ] || die "$base exists but was not completely created; recreate it: $recreate"
		die "lima.yaml changed since $base was created; recreate it: $recreate"
	fi
	hash=$(config_hash)
	echo "Creating $base (first run downloads the Debian image)..."
	lima start --name "$base" "$dir/lima.yaml" ||
		die "creating $base failed; remove the leftover with: limactl delete -f $base"
	stop_base
	echo "$hash" >"$marker"
}

ensure_base() {
	if base_ready; then
		stop_base
		return
	fi
	# Look again under the lock: another run may be creating the VM right now,
	# and then it must not be reported as broken.
	mkdir -p "$lima_home"
	mkdir "$lock" 2>/dev/null ||
		die "another run is creating $base (lock: $lock); wait for it, or if no run.sh is running remove the stale lock: rmdir $lock"
	trap 'rmdir "$lock"' EXIT
	if ! base_ready; then
		create_base
	fi
	rmdir "$lock"
	trap - EXIT
}

delete_clone() {
	case $1 in
	sp-test-*) lima delete -f "$1" ;;
	*) die "refusing to delete $1" ;;
	esac
}

# run_in_clone NAME PATTERN BUILD_DIR
# Returns 0 if the tests matching PATTERN pass and the clone is deleted.
run_in_clone() {
	local name=$1 pattern=$2 build=$3
	local log=$build/$name.log

	echo "== $pattern ($name)"
	lima clone "$base" "$name" >"$log" 2>&1 || {
		cat "$log"
		echo "FAIL: could not clone $base"
		return 1
	}

	if lima start "$name" >>"$log" 2>&1 &&
		lima copy "$build/vm.test" "$build/simple-panel" "$name:/tmp/" >>"$log" 2>&1 &&
		lima shell --workdir / "$name" sudo install -m 0755 \
			/tmp/simple-panel /usr/bin/simple-panel >>"$log" 2>&1 &&
		lima shell --workdir / "$name" sudo /tmp/vm.test \
			-test.v -test.timeout=10m "-test.run=$pattern" >"$build/$name.out" 2>&1; then
		cat "$build/$name.out"
		# What is left may still run, and the next batch would come on top of it.
		if ! delete_clone "$name" >>"$log" 2>&1; then
			tail -n 5 "$log"
			cat <<MSG
FAIL: $pattern passed, but the VM $name could not be deleted and may still run (log: $log).
  delete it:  limactl delete -f $name
MSG
			return 1
		fi
		# go test exits 0 when nothing matches; that must not look like a pass.
		if grep -q 'no tests to run' "$build/$name.out"; then
			echo "FAIL: no test matches $pattern"
			return 1
		fi
		return 0
	fi

	if [ -f "$build/$name.out" ]; then
		cat "$build/$name.out"
	else
		tail -n 30 "$log"
	fi
	cat <<MSG
FAIL: $pattern. The VM $name was kept (log: $log).
  enter it:   limactl shell $name sudo -i
  delete it:  limactl delete -f $name
MSG
	return 1
}

# Stops a process and all its descendants. It is frozen first so that it cannot
# start new children while they are being collected.
kill_tree() {
	local child
	kill -STOP "$1" 2>/dev/null || return 0
	for child in $(pgrep -P "$1"); do
		kill_tree "$child"
	done
	kill -TERM "$1" 2>/dev/null
	kill -CONT "$1" 2>/dev/null
	stopped="$stopped $1"
}

# interrupted ID BUILD_DIR
# The background jobs ignore SIGINT, so Ctrl-C has to be passed on as SIGTERM.
interrupted() {
	trap '' INT TERM
	set +e
	set +f
	local pid tries=0 name left
	echo "Interrupted; stopping this run..." >&2
	stopped=
	for pid in $(jobs -p); do
		kill_tree "$pid"
	done
	wait 2>/dev/null
	# wait only covers direct children; give the rest up to 30 s to exit.
	for pid in $stopped; do
		while kill -0 "$pid" 2>/dev/null; do
			if [ "$tries" -ge 30 ]; then
				echo "warning: process $pid is still running" >&2
				break
			fi
			tries=$((tries + 1))
			sleep 1
		done
	done
	cat "$2"/*.report 2>/dev/null
	left=$(lima list -q 2>/dev/null | grep "^sp-test-$1-")
	if [ -z "$left" ]; then
		echo "No clones of this run are left."
	else
		echo "Clones left by this run:"
		for name in $left; do
			echo "  $name   delete it: limactl delete -f $name"
		done
	fi
	exit 130
}

run_tests() {
	local jobs=${JOBS:-1}
	case $jobs in
	1 | 2) ;;
	*) die "JOBS must be 1 or 2, got $jobs" ;;
	esac

	set -f # test patterns such as TestSite.* must not expand to file names
	# shellcheck disable=SC2086 # splitting RUN into test names is intended
	set -- ${RUN:-}
	[ $# -gt 0 ] || die "nothing to run; use: make vm-test RUN=TestName"

	ensure_base

	local arch
	case $(lima list --format '{{.Arch}}' "$base") in
	aarch64) arch=arm64 ;;
	x86_64) arch=amd64 ;;
	*) die "unsupported architecture of $base" ;;
	esac

	local id build version
	id=$(date +%H%M%S)-$$
	build=$root/dist/vm/$id
	mkdir -p "$build"
	version=${VERSION:-$(git -C "$root" describe --always --dirty)}
	(
		cd "$root"
		export CGO_ENABLED=0 GOOS=linux GOARCH=$arch
		go test -c -tags vm -o "$build/vm.test" ./test/vm
		go build -trimpath -ldflags "-X main.version=$version" -o "$build/simple-panel" ./cmd/simple-panel
	)

	# shellcheck disable=SC2064 # expand id and build now, they are local
	trap "interrupted '$id' '$build'" INT TERM

	# Run in batches of $jobs and stop after a failing batch, so that clones that
	# are left (and still running) never add up to more than two. Tests always run in
	# background jobs: that way the INT trap runs at once, during "wait".
	local n=0 failed=0 i count pids
	while [ $# -gt 0 ] && [ "$failed" -eq 0 ]; do
		pids=()
		count=0
		while [ $# -gt 0 ] && [ "$count" -lt "$jobs" ]; do
			n=$((n + 1))
			count=$((count + 1))
			if [ "$jobs" -eq 1 ]; then
				run_in_clone "sp-test-$id-$n" "$1" "$build" &
			else
				run_in_clone "sp-test-$id-$n" "$1" "$build" >"$build/$count.report" 2>&1 &
			fi
			pids[count]=$!
			shift
		done
		for i in $(seq 1 "$count"); do
			wait "${pids[i]}" || failed=1
			if [ "$jobs" -gt 1 ]; then
				cat "$build/$i.report"
				rm "$build/$i.report"
			fi
		done
	done

	if [ "$failed" -ne 0 ]; then
		[ $# -eq 0 ] || echo "Not run after the failure: $*"
		exit 1
	fi
	rm -rf "$build"
}

case ${1:-} in
base) ensure_base ;;
test) run_tests ;;
*) die "usage: run.sh base|test" ;;
esac
