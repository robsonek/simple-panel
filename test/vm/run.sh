#!/usr/bin/env bash
# Runs the tests of this directory inside disposable Debian 13 VMs.
#
#   run.sh base      create the base VM if it is missing and leave it stopped
#   run.sh base-web  the same for a clone of it that has web-packages.txt installed
#   run.sh test      run each test named in $RUN in its own clone of a base VM
#   run.sh dev       run the panel in the clone sp-test-dev, for a browser on this
#                    machine; if it exists, only replace the program and restart
#   run.sh dev-stop  delete that clone with all its data
#   run.sh newest    print the newest release before this commit, by the tags; nothing if there is none
#
# RUN   space-separated test names, each passed to -test.run
# BASE  what the clones are made from: clean (default) or web
# JOBS  how many clones to run at once: 1 (default) or 2
# PORT  where dev makes the panel available on localhost: 18080 by default
# SP_VM_OUT  the directory for the logs, an absolute path: dist/vm by default
# SP_VM_NEWEST  the release that TestUpgradeFromTheNewestRelease begins with, for example 0.5.0: that of
#               "run.sh newest" by default. With "none" that test is left out, for a first release
# SP_VM_RESULTS  a file that gets a line for each test: its name, ok or FAIL, and its seconds. With it, all
#                tests run, also after a failure: the VM leaves its journal next to the log and is deleted. What
#                belongs to a test that has passed is deleted as well
#
# The clone gets cmd/simple-panel as /usr/bin/simple-panel; tests run as root.
# For tests of the package and of the setup, see needs_packages, it also gets two
# versions of the .deb in /tmp; for tests of the upgrade from a release, see
# needs_released and released_by, also the one of that; for tests of install.sh, see needs_repos, signed
# package repositories, which takes Docker and gpg on this machine; for tests of
# certificates, see needs_pebble, the ACME server Pebble, which is kept in
# dist/pebble; for tests of backups, see needs_s3, the S3 server versitygw, which is
# kept in dist/versitygw.
# A test that leaves $reboot_file behind is run again after a reboot. If it restarts the server
# itself, it also leaves $own_reboot_file, with the ID of the present boot. One that leaves
# $handover_dir behind is run again in a new clone, which gets only that directory, as
# $handover_file.
# A clone is deleted when its test passes and kept when it fails. This script
# never deletes any instance other than the sp-test-* clones it created.
#
# The exit status is 3 if a clone could not be deleted, so that nobody starts more of them, and 1 for any other failure.
#
# The VMs have the architecture of this machine: arm64 on a Mac, arm64 or amd64 on Linux.
#
# Must work with the bash 3.2 that ships with macOS.
set -euo pipefail

base=sp-base
web_base=sp-base-web
dev=sp-test-dev
dir=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$dir/../.." && pwd)
lima_home=${LIMA_HOME:-$HOME/.lima}
reboot_file=/var/lib/sp-test-reboot
own_reboot_file=/var/lib/sp-test-own-reboot
handover_dir=/var/lib/sp-test-handover
handover_file=/tmp/sp-handover.tar

# What the base VM is created from, and all files that this is made of.
template=$dir/lima.yaml
template_files=("$template")
if [ "$(uname -sm)" = "Linux x86_64" ]; then
	template=$dir/lima-amd64.yaml
	template_files+=("$template")
fi

die() {
	echo "run.sh: $*" >&2
	exit 1
}

# lima runs limactl non-interactively.
lima() {
	limactl --tty=false "$@"
}

# The functions below take the name of a base VM: $base or $web_base.

# The marker is written only after the VM was created and stopped, and records
# what it was created from. It lives in the instance directory, so deleting the
# VM removes it.
marker() {
	echo "$lima_home/$1/sp-ready"
}

# source_hash prints what the marker of a VM must contain.
source_hash() {
	case $1 in
	"$base") cat "${template_files[@]}" ;;
	"$web_base") cat "$(marker "$base")" "$dir/web-packages.txt" ;;
	esac | shasum -a 256 | cut -d' ' -f1
}

vm_exists() {
	grep -qx "$1" <<<"$(lima list -q 2>/dev/null)"
}

vm_ready() {
	vm_exists "$1" && [ -f "$(marker "$1")" ] && [ "$(cat "$(marker "$1")")" = "$(source_hash "$1")" ]
}

stop_vm() {
	if [ "$(lima list --format '{{.Status}}' "$1")" != Stopped ]; then
		echo "Stopping $1..."
		lima stop "$1"
	fi
}

create_vm() {
	local name=$1 target=vm-base hash recreate
	[ "$name" = "$base" ] || target=vm-base-web
	recreate="limactl delete -f $name && make $target"
	if vm_exists "$name"; then
		[ -f "$(marker "$name")" ] || die "$name exists but was not completely created; recreate it: $recreate"
		die "what $name was created from has changed; recreate it: $recreate"
	fi
	hash=$(source_hash "$name")
	if [ "$name" = "$base" ]; then
		echo "Creating $base (first run downloads the Debian image)..."
		lima start --name "$base" "$template"
	else
		echo "Creating $web_base (installs nginx, PHP and MariaDB)..."
		provision_web
	fi || die "creating $name failed; remove the leftover with: limactl delete -f $name"
	stop_vm "$name"
	echo "$hash" >"$(marker "$name")"
}

# provision_web runs as part of a condition, where set -e has no effect.
provision_web() {
	local build=$root/dist/vm/$web_base
	mkdir -p "$build" &&
		build_binaries "$build" &&
		lima clone "$base" "$web_base" &&
		rm -f "$(marker "$web_base")" && # a clone may bring that of its source
		lima start "$web_base" &&
		lima copy "$build/vm.test" "$build/simple-panel" "$web_base:/tmp/" &&
		# apt asks the program of the panel before it installs anything, see internal/apt/guard.go.
		lima shell --workdir / "$web_base" sudo install -m 0755 /tmp/simple-panel /usr/bin/simple-panel &&
		lima shell --workdir / "$web_base" sudo SP_TEST_PREPARE_WEB=1 /tmp/vm.test &&
		lima shell --workdir / "$web_base" sudo rm /usr/bin/simple-panel &&
		rm -rf "$build"
}

ensure_vm() {
	local name=$1
	# Lima ignores entries of its home directory that start with "_".
	local lock=$lima_home/_$name.lock
	[ "$name" = "$base" ] || ensure_vm "$base"
	if vm_ready "$name"; then
		stop_vm "$name"
		return
	fi
	# Look again under the lock: another run may be creating the VM right now,
	# and then it must not be reported as broken.
	mkdir -p "$lima_home"
	mkdir "$lock" 2>/dev/null ||
		die "another run is creating $name (lock: $lock); wait for it, or if no run.sh is running remove the stale lock: rmdir $lock"
	# shellcheck disable=SC2064 # expand lock now, it is local
	trap "rmdir '$lock'" EXIT
	if ! vm_ready "$name"; then
		create_vm "$name"
	fi
	rmdir "$lock"
	trap - EXIT
}

# guest_arch prints the GOARCH of the VMs.
guest_arch() {
	case $(lima list --format '{{.Arch}}' "$base") in
	aarch64) echo arm64 ;;
	x86_64) echo amd64 ;;
	*) die "unsupported architecture of $base" ;;
	esac
}

# selected PATTERN... prints the names of the tests that go test may run for any of
# the patterns: all that match the part for top-level tests, and every one if perl
# does not understand a pattern.
selected() (
	set +f # run_tests has turned off file name patterns
	sed -n 's/^func \(Test[[:alnum:]_]*\)(.*/\1/p' "$dir"/*_test.go |
		perl -ne '
			BEGIN { @patterns = map { s{/[^|]*}{}gr } splice @ARGV }
			for my $p (@patterns) {
				my $hit = eval { /(?:$p)/ };
				if ($hit || $@) { print; last }
			}' "$@"
)

# needs_packages TESTS tells whether these tests install the package.
needs_packages() {
	case $1 in
	*Package* | *Setup* | *SSHConfirm* | *Fail2ban* | *PHPUpgrade* | *PHPInstall* | *PHPRemoval* | *PHPReports* | *RedisUpdate* | *WithoutThePanel* | *Upgrade* | *Disaster* | *Recovery*) ;;
	*) return 1 ;;
	esac
}

# What the versions of the packages below begin with, see package_test.go. It is higher than any release,
# so that a test of an upgrade from one goes up.
test_version=999.0.0~test

# build_packages DIR puts two versions of the package into DIR, see
# package_test.go.
build_packages() {
	local arch n
	arch=$(guest_arch)
	for n in "old 1" "new 2"; do
		# shellcheck disable=SC2086 # splitting into name and number is intended
		set -- "$1" $n
		ARCH=$arch VERSION=$test_version$3 OUT=$1/$2 "$root/scripts/build-deb.sh" &&
			mv "$1/$2/simple-panel_$test_version$3_$arch.deb" "$1/simple-panel_$2.deb" || return
	done
}

# needs_released TESTS tells whether these tests begin with a version that was released.
needs_released() {
	case $1 in
	*UpgradeFrom*) ;;
	*) return 1 ;;
	esac
}

# newest_release prints the highest version that has a tag before this commit, or nothing.
newest_release() {
	local tags
	tags=$(git -C "$root" tag --list 'v[0-9]*' --merged HEAD --no-contains HEAD --sort=-version:refname) || return
	awk '!/-/ && !found++ {print substr($0, 2)}' <<<"$tags"
}

# released_by TESTS prints the versions that these tests begin with: 0.1.3 for TestUpgradeFrom013,
# and for TestUpgradeFromTheNewestRelease that one.
released_by() {
	local newest=
	case $1 in
	*UpgradeFromTheNewestRelease*)
		newest=${SP_VM_NEWEST:-}
		[ -n "$newest" ] || newest=$(newest_release) || return
		[ -n "$newest" ] || die "there is no tag of an earlier release here; get them with: git fetch --tags. If this is the first release, leave out the upgrade with SP_VM_NEWEST=none"
		;;
	esac
	{
		grep -oE 'UpgradeFrom[0-9]{3}' <<<"$1" | sed -E 's/.*(.)(.)(.)$/\1.\2.\3/' || true
		[ -z "$newest" ] || echo "$newest"
	} | sort -u
}

# build_released DIR VERSION puts the package of that version into DIR. It is made from its tag, in a
# clone outside of this repository, by the script that has made the release.
build_released() (
	released=$2
	arch=$(guest_arch)
	work=$(mktemp -d /tmp/sp-released.XXXXXX) || exit
	trap 'rm -rf "$work"' EXIT
	git clone --quiet --shared --no-checkout "$root" "$work/src" || exit
	git -C "$work/src" checkout --quiet --detach "v$released" ||
		die "there is no tag v$released here; get it with: git fetch --tags"
	ARCH=$arch VERSION=$released OUT=$work "$work/src/scripts/build-deb.sh" &&
		mv "$work/simple-panel_${released}_$arch.deb" "$1/simple-panel_released-$released.deb"
)

# needs_repos TESTS tells whether these tests install from a repository.
needs_repos() {
	case $1 in
	*InstallFrom*) ;;
	*) return 1 ;;
	esac
}

# needs_pebble TESTS tells whether these tests order certificates.
needs_pebble() {
	case $1 in
	*TLS*) ;;
	*) return 1 ;;
	esac
}

# needs_s3 TESTS tells whether these tests have a remote repository on S3.
needs_s3() {
	case $1 in
	*Backup* | *Disaster* | *S3*) ;;
	*) return 1 ;;
	esac
}

# get_s3 DIR puts an S3 server into DIR. To update, take the version and the digests
# of a release from https://github.com/versity/versitygw/releases.
get_s3() {
	local arch file digest cache=$root/dist/versitygw version=v1.12.0
	arch=$(guest_arch)
	case $arch in
	arm64) arch=arm64 digest=3d7f2cf798db0d50029af945a713cf0377b67a50d314b0ad3f4b0fe47970d7b6 ;;
	amd64) arch=x86_64 digest=15b44981a0e50e3c96eaa44c416b396a12122fe3f625e71f2db1c26cf36d508e ;;
	esac
	file=versitygw_${version}_Linux_$arch
	mkdir -p "$cache"
	if ! echo "$digest  $cache/$file.tar.gz" | shasum -a 256 --check --status 2>/dev/null; then
		curl -fsSL --retry 3 --connect-timeout 20 --max-time 300 -o "$cache/$file.part" "https://github.com/versity/versitygw/releases/download/$version/$file.tar.gz" || return
		echo "$digest  $cache/$file.part" | shasum -a 256 --check --status || {
			echo "$file.tar.gz has another digest than expected" >&2
			return 1
		}
		mv "$cache/$file.part" "$cache/$file.tar.gz" || return
	fi
	tar -xzf "$cache/$file.tar.gz" -O "$file/versitygw" >"$1/versitygw" && chmod 755 "$1/versitygw"
}

# get_pebble DIR puts the ACME server of Let's Encrypt for tests, and its DNS
# server, into DIR. To update, take the version and the digests of a release from
# https://github.com/letsencrypt/pebble/releases.
get_pebble() {
	local arch name file digest cache=$root/dist/pebble version=v2.10.3
	arch=$(guest_arch)
	mkdir -p "$cache"
	for name in pebble pebble-challtestsrv; do
		file=$name-linux-$arch.tar.gz
		case $file in
		pebble-linux-arm64.tar.gz) digest=1dc8fa9b1dd68529eb62fe685d3a40d5929cea8a17fefbff0940aed0901a1a47 ;;
		pebble-linux-amd64.tar.gz) digest=7e33cf3e426b67e9e647c44e8cc91683caa8ab331f7a99e5e27fcee291c4c7e2 ;;
		pebble-challtestsrv-linux-arm64.tar.gz) digest=3e8af6b09afbe06f8274caeeabccf4972fd433226d6592e6cc7bf90006cc1982 ;;
		pebble-challtestsrv-linux-amd64.tar.gz) digest=00b2c5ef525cd8ad56cda898a7cac6169a10b0fd3f2a7456fe0cec92e7b36cb6 ;;
		esac
		if ! echo "$digest  $cache/$version-$file" | shasum -a 256 --check --status 2>/dev/null; then
			curl -fsSL --retry 3 --connect-timeout 20 --max-time 300 -o "$cache/$version-$file.part" "https://github.com/letsencrypt/pebble/releases/download/$version/$file" || return
			echo "$digest  $cache/$version-$file.part" | shasum -a 256 --check --status || {
				echo "$file has another digest than expected" >&2
				return 1
			}
			mv "$cache/$version-$file.part" "$cache/$version-$file" || return
		fi
		tar -xzf "$cache/$version-$file" -O "$name-linux-$arch/linux/$arch/$name" >"$1/$name" || return
		chmod 755 "$1/$name" || return
	done
}

# build_repos DIR puts repos.tar into DIR, see install_test.go. Its keys live in
# a temporary directory of gpg's and are deleted with it.
build_repos() (
	gnupg=$(mktemp -d /tmp/sp-gpg.XXXXXX) || exit # short, for the agent's socket
	trap 'gpgconf --homedir "$gnupg" --kill all; rm -rf "$gnupg"' EXIT
	export GNUPGHOME=$gnupg SP_REPO_URL=http://repo.test:8000
	set +f # run_tests has turned off file name patterns
	work=$1/repos
	mkdir -p "$work/out" &&
		a=$(new_signing_key a@example.invalid) && b=$(new_signing_key b@example.invalid) &&
		c=$(new_signing_key c@example.invalid) || exit
	gpg --armor --export "$a" >"$work/a.asc" && gpg --armor --export "$a" "$b" >"$work/ab.asc" || exit
	for arch in amd64 arm64; do
		ARCH=$arch VERSION=${test_version}1 OUT=$work/old KEYRING=$work/a.asc "$root/scripts/build-deb.sh" &&
			ARCH=$arch VERSION=${test_version}2 OUT=$work/new KEYRING=$work/ab.asc "$root/scripts/build-deb.sh" || exit
	done
	out=$work/out
	publish() { # DIR KEY EXTRA-KEY PACKAGE...
		(
			[ -z "$3" ] || export SP_EXTRA_KEYS="$3"
			SP_REPO_DIR=$out/$1 SP_SIGNING_KEY=$2 "$root/scripts/build-repo.sh" "${@:4}"
		)
	}
	publish repo "$a" "" "$work"/old/*.deb &&
		cp -R "$out/repo" "$out/new" && publish new "$a" "$b" "$work"/new/*.deb &&
		cp -R "$out/new" "$out/rotated" && publish rotated "$b" "$a" "$work"/new/*.deb &&
		publish other "$b" "" "$work"/old/*.deb &&
		publish lost "$c" "" "$work"/old/*.deb &&
		rm -rf "$out"/*.previous &&
		COPYFILE_DISABLE=1 tar -C "$out" -cf "$1/repos.tar" . &&
		rm -rf "$work"
)

# new_signing_key EMAIL creates a key without a passphrase in GNUPGHOME and
# prints its fingerprint.
new_signing_key() {
	gpg --batch --quiet --passphrase '' --quick-generate-key "test <$1>" ed25519 sign 1d >&2 &&
		gpg --list-secret-keys --with-colons "<$1>" | awk -F: '/^fpr/ {print $10; exit}'
}

# build_binaries DIR puts vm.test and simple-panel for the guests into DIR.
build_binaries() {
	local arch version
	arch=$(guest_arch)
	version=${VERSION:-$(git -C "$root" describe --always --dirty)}
	(
		cd "$root" || exit
		export CGO_ENABLED=0 GOOS=linux GOARCH=$arch
		go test -c -tags vm -o "$1/vm.test" ./test/vm &&
			go build -trimpath -ldflags "-X main.version=$version" -o "$1/simple-panel" ./cmd/simple-panel
	)
}

delete_clone() {
	case $1 in
	sp-test-*) lima delete -f "$1" ;;
	*) die "refusing to delete $1" ;;
	esac
}

# send_files NAME BUILD_DIR copies what the tests need into the guest. A reboot
# empties /tmp.
send_files() {
	# The units are for tests of backups that do not install the package, and the documentation
	# has the commands that some tests try.
	local files=("$2/vm.test" "$2/simple-panel" "$root/packaging/simple-panel-backup.service" "$root/packaging/simple-panel-backup.timer") more
	for more in backups recovery php-without-sury laravel deployment wordpress status own-settings; do
		files+=("$root/docs/$more.md")
	done
	while IFS= read -r more; do
		files+=("$more")
	done < <(find "$2" -maxdepth 1 -name 'simple-panel_released-*.deb')
	for more in simple-panel_old.deb simple-panel_new.deb repos.tar pebble pebble-challtestsrv versitygw; do
		[ ! -f "$2/$more" ] || files+=("$2/$more")
	done
	lima copy "${files[@]}" "$1:/tmp/"
}

# test_in NAME PATTERN
test_in() {
	lima shell --workdir / "$1" sudo /tmp/vm.test -test.v -test.timeout=30m "-test.run=$2"
}

# start_vm NAME BUILD_DIR starts a VM of a test. Lima looks for free ports for the login and for the DNS, and lets go of
# them again before it uses them. If a connection of the other VM gets one in between, Lima or QEMU ends at once. Nothing
# of the VM has begun then, so that is no fault of the test: it is tried once more, and the report says so. A VM that does
# not come up is one.
start_vm() {
	local said
	said=$(lima start "$1" 2>&1) && echo "$said" && return
	said="$said
What Lima has written meanwhile:
$(tail -n 40 "$lima_home/$1/ha.stderr.log" 2>&1 || true)"
	echo "$said"
	grep -qE 'Driver stopped due to error|address already in use' <<<"$said" || return
	echo "NOTE: the VM $1 did not start, because Lima or QEMU ended with an error. It was started once more (log: $2/$1.log)." |
		tee -a "$2/$1.note"
	lima stop --force "$1"
	sleep 5
	lima start "$1"
}

# after_reboot NAME PATTERN BUILD_DIR runs the tests again after a reboot, if
# they asked for one.
after_reboot() {
	local asked try
	# If a test restarts the server itself, it may not answer for a while.
	for ((try = 1; ; try++)); do
		asked=$(lima shell --workdir / "$1" sudo sh -c "if [ -e $own_reboot_file ]; then cat $own_reboot_file; elif [ -e $reboot_file ]; then echo yes; fi") && break
		[ "$try" -lt 90 ] || return
		sleep 2
	done
	case $asked in
	"") return 0 ;;
	yes) ;;
	*)
		# The test restarts the server itself, and has left the ID of the boot before that. To stop
		# the VM as well would get into the way of that.
		echo "Waiting until $1 has restarted..."
		for ((try = 1; ; try++)); do
			lima shell --workdir / "$1" sudo grep -qvxF "$asked" /proc/sys/kernel/random/boot_id 2>/dev/null && break
			[ "$try" -lt 90 ] || return
			sleep 2
		done
		send_files "$1" "$3" >&2 && test_in "$1" "$2"
		return
		;;
	esac
	echo "Rebooting $1..."
	lima stop "$1" >&2 && start_vm "$1" "$3" >&2 && send_files "$1" "$3" >&2 && test_in "$1" "$2"
}

# in_new_clone SOURCE NAME PATTERN BUILD_DIR runs the tests again in a new clone with
# the same name, if they have left something for it.
in_new_clone() {
	local file=$4/$2.handover
	lima shell --workdir / "$2" sudo sh -c "[ ! -e $handover_dir ] || tar -C $handover_dir -cf - ." >"$file" || return
	[ -s "$file" ] || return 0
	echo "Losing $2 and starting a new one..."
	delete_clone "$2" >&2 && lima clone "$1" "$2" >&2 && start_vm "$2" "$4" >&2 && send_files "$2" "$4" >&2 &&
		lima copy "$file" "$2:$handover_file" >&2 &&
		lima shell --workdir / "$2" sudo install -m 0755 /tmp/simple-panel /usr/bin/simple-panel >&2 &&
		test_in "$2" "$3"
}

# run_in_clone SOURCE NAME PATTERN BUILD_DIR
# Returns 0 if the tests matching PATTERN pass and the clone is deleted, and 2 if one is left that nobody wants.
run_in_clone() {
	local source=$1 name=$2 pattern=$3 build=$4
	local log=$build/$name.log

	echo "== $pattern ($name)"
	lima clone "$source" "$name" >"$log" 2>&1 || {
		cat "$log"
		echo "FAIL: could not clone $source"
		return 1
	}

	if start_vm "$name" "$build" >>"$log" 2>&1 &&
		send_files "$name" "$build" >>"$log" 2>&1 &&
		lima shell --workdir / "$name" sudo install -m 0755 \
			/tmp/simple-panel /usr/bin/simple-panel >>"$log" 2>&1 &&
		test_in "$name" "$pattern" >"$build/$name.out" 2>&1 &&
		after_reboot "$name" "$pattern" "$build" >>"$build/$name.out" 2>>"$log" &&
		in_new_clone "$source" "$name" "$pattern" "$build" >>"$build/$name.out" 2>>"$log"; then
		cat "$build/$name.out"
		# What is left may still run, and the next batch would come on top of it.
		if ! delete_clone "$name" >>"$log" 2>&1; then
			tail -n 5 "$log"
			cat <<MSG
FAIL: $pattern passed, but the VM $name could not be deleted and may still run (log: $log).
  delete it:  limactl delete -f $name
MSG
			return 2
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
	if [ -n "${SP_VM_RESULTS:-}" ]; then
		echo "FAIL: $pattern (log and journal: $build/$name.*)."
		lima shell --workdir / "$name" sudo timeout 60 journalctl --boot --no-pager >"$build/$name.journal" 2>>"$log" </dev/null
		cp "$lima_home/$name/serial.log" "$build/$name.serial" 2>/dev/null
		cp "$lima_home/$name/ha.stderr.log" "$build/$name.qemu" 2>/dev/null
		delete_clone "$name" >>"$log" 2>&1 && return 1
		echo "The VM $name could not be deleted and may still run (log: $log)."
		return 2
	fi
	cat <<MSG
FAIL: $pattern. The VM $name was kept (log: $log).
  enter it:   limactl shell $name sudo -i
  delete it:  limactl delete -f $name
MSG
	return 1
}

# timed_in_clone is run_in_clone with a line for $SP_VM_RESULTS.
timed_in_clone() {
	local result=ok status=0 began=$SECONDS name=${3#^}
	run_in_clone "$@" || result=FAIL status=$?
	[ ! -e "$4/$2.note" ] || cat "$4/$2.note"
	if [ -n "${SP_VM_RESULTS:-}" ]; then
		echo "${name%\$} $result $((SECONDS - began))" >>"$SP_VM_RESULTS"
		[ "$result" != ok ] || rm -f "$4/$2.log" "$4/$2.out" "$4/$2.note" "$4/$2.handover"
	fi
	return "$status"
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

	local source
	case ${BASE:-clean} in
	clean) source=$base ;;
	web) source=$web_base ;;
	*) die "BASE must be clean or web, got $BASE" ;;
	esac

	set -f # test patterns such as TestSite.* must not expand to file names
	# shellcheck disable=SC2086 # splitting RUN into test names is intended
	set -- ${RUN:-}
	[ $# -gt 0 ] || die "nothing to run; use: make vm-test RUN=TestName"
	if [ "${SP_VM_NEWEST:-}" = none ]; then
		local test kept=
		for test; do
			case $test in
			TestUpgradeFromTheNewestRelease) echo "LEFT OUT: $test, because there is no earlier release" ;;
			*) kept="$kept $test" ;;
			esac
		done
		# shellcheck disable=SC2086 # as above
		set -- $kept
		[ $# -gt 0 ] || return 0
	fi

	ensure_vm "$source"

	local id build tests version versions
	id=$(date +%H%M%S)-$$
	build=${SP_VM_OUT:-$root/dist/vm}/$id
	mkdir -p "$build"
	build_binaries "$build"
	tests=$(selected "$@")
	! needs_packages "$tests" || build_packages "$build"
	if needs_released "$tests"; then
		versions=$(released_by "$tests")
		for version in $versions; do
			build_released "$build" "$version"
		done
	fi
	! needs_repos "$tests" || build_repos "$build"
	! needs_pebble "$tests" || get_pebble "$build"
	! needs_s3 "$tests" || get_s3 "$build"

	# shellcheck disable=SC2064 # expand id and build now, they are local
	trap "interrupted '$id' '$build'" INT TERM

	# Run in batches of $jobs and stop after a failing batch, so that clones that
	# are left (and still running) never add up to more than two. Tests always run in
	# background jobs: that way the INT trap runs at once, during "wait".
	local n=0 failed=0 left='' i count pids
	while [ $# -gt 0 ] && { [ "$failed" -eq 0 ] || [ -n "${SP_VM_RESULTS:-}" ] && [ -z "$left" ]; }; do
		pids=()
		count=0
		while [ $# -gt 0 ] && [ "$count" -lt "$jobs" ]; do
			n=$((n + 1))
			count=$((count + 1))
			if [ "$jobs" -eq 1 ]; then
				timed_in_clone "$source" "sp-test-$id-$n" "$1" "$build" &
			else
				timed_in_clone "$source" "sp-test-$id-$n" "$1" "$build" >"$build/$count.report" 2>&1 &
			fi
			pids[count]=$!
			shift
		done
		for i in $(seq 1 "$count"); do
			wait "${pids[i]}" || {
				[ $? -ne 2 ] || left=1
				failed=1
			}
			if [ "$jobs" -gt 1 ]; then
				cat "$build/$i.report"
				rm "$build/$i.report"
			fi
		done
	done

	if [ "$failed" -ne 0 ]; then
		[ $# -eq 0 ] || echo "Not run after the failure: $*"
		[ -z "$left" ] || exit 3
		exit 1
	fi
	rm -rf "$build"
}

run_dev() {
	local port=${PORT:-18080} build=$root/dist/vm/$dev path
	if ! vm_exists "$dev"; then
		# A panel elsewhere would look like this one.
		! nc -z 127.0.0.1 "$port" 2>/dev/null || die "port $port is in use, choose another one: make vm-dev PORT=18081"
		ensure_vm "$web_base"
		echo "Cloning $web_base as $dev..."
		lima clone "$web_base" "$dev" >/dev/null 2>&1 || die "could not clone $web_base; remove the leftover with: make vm-dev-stop"
	fi
	if [ "$(lima list --format '{{.Status}}' "$dev")" != Running ]; then
		echo "Starting $dev..."
		lima start "$dev" >/dev/null 2>&1 || die "$dev does not start; look at $lima_home/$dev/ha.stderr.log or start over: make vm-dev-stop vm-dev"
	fi
	mkdir -p "$build"
	build_binaries "$build"
	send_files "$dev" "$build"
	rm -rf "$build"
	lima shell --workdir / "$dev" sudo install -m 0755 /tmp/simple-panel /usr/bin/simple-panel
	echo "Starting the panel..."
	path=$(lima shell --workdir / "$dev" sudo SP_TEST_DEV="127.0.0.1:$port" /tmp/vm.test)

	# Lima forwards ports of 127.0.0.1 in the guest, with a short delay.
	local tries=0
	until curl -fsS -o /dev/null "http://localhost:$port/login" 2>/dev/null; do
		tries=$((tries + 1))
		[ "$tries" -lt 20 ] || die "the panel runs, but port $port of $dev is not forwarded"
		sleep 1
	done
	cat <<MSG

The panel:        http://localhost:$port/ (not in Safari, which keeps no secure cookie for localhost)
A new account:    http://localhost:$port$path (works once, for 30 minutes)

  newer code:     make vm-dev
  logs:           limactl shell $dev sudo journalctl -f -u simple-panel -u simple-panel-agent
  a site:         limactl shell $dev curl -k --resolve DOMAIN:443:127.0.0.1 https://DOMAIN/
  delete it all:  make vm-dev-stop
MSG
}

stop_dev() {
	if vm_exists "$dev"; then
		delete_clone "$dev"
	else
		echo "$dev does not exist."
	fi
}

case ${1:-} in
base) ensure_vm "$base" ;;
base-web) ensure_vm "$web_base" ;;
test) run_tests ;;
dev) run_dev ;;
dev-stop) stop_dev ;;
newest) newest_release ;;
*) die "usage: run.sh base|base-web|test|dev|dev-stop|newest" ;;
esac
