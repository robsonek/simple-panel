#!/usr/bin/env bash
# Installs simple-panel, a hosting control panel, on a clean Debian 13:
#
#   curl -fsSL https://HOST/install.sh | sudo bash
#
# It adds the apt repository of simple-panel, installs the package and runs
# "simple-panel setup", which gets the arguments given to this script:
#
#   curl -fsSL https://HOST/install.sh | sudo bash -s -- --email you@example.com
#
# It is safe to run again. Everything happens in main, which the last line
# calls, so that a download cut short does nothing.
set -euo pipefail

# scripts/build-repo.sh fills these in when it publishes this file.
repo_url='@SP_REPO_URL@'
repo_key='@SP_REPO_KEY@'

keyring=/usr/share/keyrings/simple-panel-archive-keyring.asc
source_list=/etc/apt/sources.list.d/simple-panel.sources
preferences=/etc/apt/preferences.d/simple-panel.pref

# Used by add_repository and restore_files.
saved=
unverified=
apt_output=

die() {
	echo "install.sh: $*" >&2
	exit 1
}

# update runs "apt-get update", with further options, and waits while another
# run of apt is at work. It leaves what apt printed in apt_output.
update() {
	local try status
	for ((try = 1; ; try++)); do
		status=0
		apt_output=$(apt-get ${1+"$@"} update </dev/null 2>&1) || status=$?
		printf '%s\n' "$apt_output"
		if [[ $status == 0 || $apt_output != *'Could not get lock'* || $try == 120 ]]; then
			return "$status"
		fi
		echo 'Another package operation is running; waiting for it.'
		sleep 5
	done
}

# restore_files puts back what was there before add_repository, unless apt has
# accepted the repository, and removes the temporary directory.
restore_files() {
	local file
	# The terminal may be gone; nothing here may stop half-way.
	trap '' INT TERM HUP PIPE
	[[ -n $saved ]] || return 0
	set +e
	if [[ -n $unverified ]]; then
		for file in "$keyring" "$preferences" "$source_list"; do
			if [[ -e $saved/${file##*/} ]]; then
				cp -p "$saved/${file##*/}" "$file"
			else
				rm -f "$file"
			fi
		done
	fi
	rm -rf "$saved"
	saved=
	set -e
}

# cause prints the first error or warning of apt, which says what is wrong.
cause() {
	local line
	while IFS= read -r line; do
		if [[ $line == [EW]:\ * ]]; then
			echo ": ${line:3}"
			return
		fi
	done <<<"$apt_output"
}

# add_repository writes the three files that add the repository. apt must be
# able to verify it, or the files are left as they were.
add_repository() {
	local host file
	host=${repo_url#*://}
	host=${host%%/*}
	host=${host%%:*}
	# Also after Ctrl-C or a lost connection.
	trap restore_files EXIT
	trap 'exit 130' INT TERM HUP PIPE
	saved=$(mktemp -d)
	for file in "$keyring" "$preferences" "$source_list"; do
		[[ ! -e $file ]] || cp -p "$file" "$saved/"
	done
	unverified=yes

	printf '%s\n' "$repo_key" >"$keyring"
	# The repository may offer the panel and nothing else.
	cat >"$preferences" <<PREF
Explanation: Managed by simple-panel; changes are overwritten.
Package: *
Pin: origin $host
Pin-Priority: -1

Explanation: What this repository is for.
Package: simple-panel
Pin: origin $host
Pin-Priority: 500
PREF
	cat >"$source_list" <<SOURCE
# Managed by simple-panel; changes are overwritten.
Types: deb
URIs: $repo_url/
Suites: stable
Components: main
Signed-By: $keyring
SOURCE

	# This source alone, and strictly: a plain update succeeds even if a source
	# cannot be verified.
	if ! update -o Dir::Etc::sourcelist="$source_list" -o Dir::Etc::sourceparts=- \
		-o APT::Get::List-Cleanup=0 -o APT::Update::Error-Mode=any; then
		die "apt cannot read or verify the repository at $repo_url$(cause); nothing was installed"
	fi
	unverified=
	restore_files
	trap - EXIT INT TERM HUP PIPE
}

main() {
	[[ ($repo_url == http://* || $repo_url == https://*) && $repo_key == *'BEGIN PGP PUBLIC KEY BLOCK'* ]] ||
		die "this is the template of the installer, without a repository and its key; download install.sh from the address where simple-panel is published"
	[[ $(id -u) == 0 ]] || die "run this as root, for example: curl -fsSL $repo_url/install.sh | sudo bash"
	{ grep -qx 'ID=debian' /etc/os-release && grep -qx 'VERSION_ID="13"' /etc/os-release; } ||
		die "simple-panel needs Debian 13 (trixie)"
	case $(dpkg --print-architecture) in
	amd64 | arm64) ;;
	*) die "simple-panel needs an amd64 or arm64 processor" ;;
	esac

	# apt's messages are read above, so they must be English.
	export DEBIAN_FRONTEND=noninteractive LC_ALL=C.UTF-8
	umask 022
	echo "Adding the package repository of simple-panel..."
	add_repository
	echo "Installing simple-panel..."
	update || die "apt-get update failed (see above); run this again once it works"
	apt-get -o DPkg::Lock::Timeout=600 install -y simple-panel </dev/null ||
		die "the package could not be installed (see above); run this again once that is solved"
	# The setup asks its questions on the terminal, not on stdin.
	exec simple-panel setup "$@" </dev/null
}

{ main "$@"; }
