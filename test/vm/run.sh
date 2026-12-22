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

die() {
	echo "run.sh: $*" >&2
	exit 1
}

# lima runs limactl non-interactively.
lima() {
	limactl --tty=false "$@"
}

ensure_base() {
	if ! grep -qx "$base" <<<"$(lima list -q 2>/dev/null)"; then
		echo "Creating $base (first run downloads the Debian image)..."
		lima start --name "$base" "$dir/lima.yaml" ||
			die "creating $base failed; remove the leftover with: limactl delete -f $base"
	fi
	if [ "$(lima list --format '{{.Status}}' "$base")" != Stopped ]; then
		echo "Stopping $base..."
		lima stop "$base"
	fi
}

delete_clone() {
	case $1 in
	sp-test-*) lima delete -f "$1" ;;
	*) die "refusing to delete $1" ;;
	esac
}

# run_in_clone NAME PATTERN BUILD_DIR
# Returns 0 and deletes the clone if the tests matching PATTERN pass.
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
		delete_clone "$name" >>"$log" 2>&1 || echo "warning: could not delete $name"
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

	trap 'echo "Interrupted; clones may be left: limactl list | grep sp-test-'"$id"'" >&2; exit 130' INT TERM

	# Run in batches of $jobs and stop after a failing batch, so that kept
	# (still running) clones never add up to more than two.
	local n=0 failed=0 i pids
	while [ $# -gt 0 ] && [ "$failed" -eq 0 ]; do
		pids=()
		i=0
		while [ $# -gt 0 ] && [ "$i" -lt "$jobs" ]; do
			n=$((n + 1))
			i=$((i + 1))
			if [ "$jobs" -eq 1 ]; then
				run_in_clone "sp-test-$id-$n" "$1" "$build" || failed=1
			else
				run_in_clone "sp-test-$id-$n" "$1" "$build" >"$build/$n.report" 2>&1 &
				pids[i]=$!
			fi
			shift
		done
		if [ "$jobs" -gt 1 ]; then
			local first=$((n - i))
			for i in $(seq 1 "$i"); do
				wait "${pids[i]}" || failed=1
				cat "$build/$((first + i)).report"
			done
		fi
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
