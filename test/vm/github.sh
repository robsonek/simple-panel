#!/usr/bin/env bash
# The steps of .github/workflows/vm.yml, which runs the tests for the VMs on computers of GitHub. Each of them is a
# new Ubuntu 24.04 that nobody uses afterwards, with 4 processors, 16 GB and KVM.
#
#   github.sh prepare         install Lima and QEMU
#   github.sh pack FILE       make both base VMs and put them into FILE
#   github.sh unpack FILE     take them out of it
#   github.sh run DIR         run the tests of one share; DIR gets what is kept of it
#
# TESTS   the names of the tests, or all
# SHARES  how many computers there are, and SHARE which of them this is
set -euo pipefail

die() {
	echo "github.sh: $*" >&2
	exit 1
}

# To update Lima, take the version and the digest of lima-VERSION-Linux-x86_64.tar.gz in SHA256SUMS of a release from
# https://github.com/lima-vm/lima/releases.
lima_version=2.3.2
lima_digest=3abeb717581deae347d8ef0ae3e27483ece12b21416000774f6865008dafe399

prepare() {
	local file=lima-$lima_version-Linux-x86_64.tar.gz dir
	[ -e /dev/kvm ] || die "this computer has no KVM"
	sudo chmod 0666 /dev/kvm
	# Ubuntu signs its packages, and keeps only the newest ones, so no version can be named here.
	echo "Updating package lists"
	sudo apt-get -qq -o Acquire::Retries=3 -o Acquire::http::Timeout=30 update
	echo "Installing QEMU"
	sudo DEBIAN_FRONTEND=noninteractive apt-get -qq -o Acquire::Retries=3 -o Acquire::http::Timeout=30 install -y --no-install-recommends qemu-system-x86 qemu-utils ovmf >/dev/null
	echo "Downloading Lima"
	dir=$(mktemp -d)
	curl -fsSL --retry 3 --connect-timeout 20 --max-time 120 -o "$dir/$file" "https://github.com/lima-vm/lima/releases/download/v$lima_version/$file"
	echo "$lima_digest  $dir/$file" | sha256sum --check --quiet
	sudo tar -xzf "$dir/$file" -C /usr/local
	rm -r "$dir"
	limactl --version
	qemu-system-x86_64 --version | head -n 1
	nproc
	free -m
	df -h / /home
}

# The key in _config, with which Lima logs in to the VMs, goes along. It is as old as this run and opens nothing else.
pack() {
	test/vm/run.sh base-web
	tar -C "$HOME" --sparse --exclude='*.sock' --exclude='*.sock.*' --exclude='*.pid' --exclude='*.log' -cf - .lima | zstd -q -T0 -3 -o "$1"
	ls -lh "$1"
}

unpack() {
	zstd -q -d -c "$1" | tar -C "$HOME" --sparse -xf -
	rm "$1"
	own_address_of_github
	limactl list
}

# Some of these computers send api.github.com to a program of their own at 127.0.0.2. A VM would ask itself there, and
# Composer gets the packages for the tests from that name. Lima reads this file for each VM that it starts.
own_address_of_github() {
	local address
	[[ $(getent ahostsv4 api.github.com || true) == 127.* ]] || return 0
	address=$(dig +short +time=5 +tries=3 api.github.com @1.1.1.1 | sed -n '/^[0-9.]*$/p')
	address=${address%%$'\n'*}
	[ -n "$address" ] || die "no address of api.github.com"
	printf 'hostResolver:\n  hosts:\n    api.github.com: %s\n' "$address" >"$HOME/.lima/_config/override.yaml"
	echo "api.github.com is $address in the VMs, and not an address of this computer"
}

run() {
	local plan base names ended status=0 args=()
	mkdir -p "$1"
	[ "${TESTS:-all}" = all ] || read -r -a args <<<"$TESTS"
	plan=$(go run ./test/vm/shares -of "$SHARES" -number "$SHARE" ${args[@]+"${args[@]}"})
	echo "$plan"
	export SP_VM_OUT=$1 SP_VM_RESULTS=$1/results-$SHARE.txt
	while read -r base names; do
		[ -n "$names" ] || continue
		ended=0
		RUN=$names BASE=$base JOBS=2 test/vm/run.sh test </dev/null || ended=$?
		[ "$ended" -eq 0 ] || status=1
		# A VM is left that takes memory and processors. The tests that do not run now have no result, which the last job
		# of the workflow finds.
		[ "$ended" -ne 3 ] || {
			echo "A VM could not be deleted, so this share ends here."
			break
		}
	done <<<"$plan"
	# run.sh has kept what belongs to the tests that have failed. The programs and packages are large, and can be built.
	find "$1" -type f ! -name '*.txt' ! -name '*.log' ! -name '*.out' ! -name '*.journal' ! -name '*.serial' ! -name '*.qemu' ! -name '*.note' -delete
	return "$status"
}

cd "$(dirname "$0")/../.."
case ${1:-} in
prepare) prepare ;;
pack | unpack | run)
	[[ ${2:-} == /* ]] || die "$1 takes an absolute path"
	"$1" "$2"
	;;
*) die "usage: github.sh prepare | pack FILE | unpack FILE | run DIR" ;;
esac
