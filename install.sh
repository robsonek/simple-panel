#!/usr/bin/env bash
# Installs SimplePanel, a hosting control panel, as the first command on a fresh Debian 13:
#
#   curl -fsSL https://HOST/install.sh | sudo bash
#
# It adds the apt repository of SimplePanel, installs the package and runs
# "simple-panel setup", which gets the arguments given to this script:
#
#   curl -fsSL https://HOST/install.sh | sudo bash -s -- --domain panel.example.com
#
# If it is interrupted, the same command goes on. Everything happens in main, which the last line
# calls, so that a download cut short does nothing.
set -euo pipefail

# scripts/build-repo.sh fills these in when it publishes this file.
repo_url='https://robsonek.github.io/simple-panel'
repo_key='-----BEGIN PGP PUBLIC KEY BLOCK-----

mDMEayv4FBYJKwYBBAHaRw8BAQdA6J6E+7yA1I3X0R6r6BJrAQT5kFKrmlICMP+f
dTs0PHa0OXNpbXBsZS1wYW5lbCByZWxlYXNlcyA8cm9ic29uZWtAdXNlcnMubm9y
ZXBseS5naXRodWIuY29tPoi1BBMWCgBdFiEEyaBBRf6ewE6aETNaOv00VFwdm5MF
Amsr+BQbFIAAAAAABAAObWFudTIsMi41KzEuMTIsMCwzAhsDBQkDwmcABQsJCAcC
AiICBhUKCQgLAgQWAgMBAh4HAheAAAoJEDr9NFRcHZuTOV0BAO5SkK07l38A6jhu
1Be6Sf7JTnARJ0ywTj7PDr9YXtNpAP9TMA0SYyIpSqKWH+k7Eck7ApeYbihkPdYW
I/foQd/eCg==
=xwhl
-----END PGP PUBLIC KEY BLOCK-----'

keyring=/usr/share/keyrings/simple-panel-archive-keyring.asc
source_list=/etc/apt/sources.list.d/simple-panel.sources
preferences=/etc/apt/preferences.d/simple-panel.pref
terminal=/dev/tty

# Used by add_repository and restore_files.
saved=
unverified=
apt_output=

die() {
	echo "install.sh: $*" >&2
	exit 1
}

# run_apt runs apt-get, shows what it prints and also leaves that in apt_output. It
# waits while another run of apt is at work, which a new server does by itself.
run_apt() {
	local try status line
	for ((try = 1; ; try++)); do
		status=1
		apt_output=
		# The last line has the exit status.
		while IFS= read -r line; do
			case $line in
			'') ;;
			exit-status:*) status=${line#*:} ;;
			*)
				printf '%s\n' "$line"
				apt_output+=$line$'\n'
				;;
			esac
		done < <(apt-get "$@" </dev/null 2>&1 && printf '\nexit-status:0\n' || printf '\nexit-status:%s\n' "$?")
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
	# Also after Ctrl-C or a lost connection. That brings several signals at once, and an
	# exit during the EXIT trap ends that trap, so the files are put back before the exit.
	trap restore_files EXIT
	trap 'restore_files; exit 130' INT TERM HUP PIPE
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
	if ! run_apt -o Dir::Etc::sourcelist="$source_list" -o Dir::Etc::sourceparts=- \
		-o APT::Get::List-Cleanup=0 -o APT::Update::Error-Mode=any update; then
		die "apt cannot read or verify the repository at $repo_url$(cause); nothing was installed"
	fi
	# And together with all others. If another file has the same repository with another
	# key, apt refuses everything, also the security updates.
	if ! apt_output=$(apt-get indextargets 2>&1 >/dev/null </dev/null); then
		die "apt cannot use the repository at $repo_url together with the other sources of this server$(cause); nothing was installed"
	fi
	unverified=
	restore_files
	trap - EXIT INT TERM HUP PIPE
}

# ask_first wants a yes before anything changes. Stdin is this script, so the answer comes from the terminal. If the
# repository is there, somebody has said yes already, and an earlier run was interrupted.
ask_first() {
	local answer=
	[[ " $* " != *' --non-interactive '* && ! -e $source_list ]] || return 0
	{ : <"$terminal"; } 2>/dev/null ||
		die "there is no terminal to ask a question on; to install without questions, add: -s -- --non-interactive"
	echo 'Is this a fresh Debian 13? SimplePanel sets up this server in its own way and overwrites'
	printf 'the settings that are there. [y/N] '
	read -r answer <"$terminal" || true
	case $answer in
	[yY] | [yY][eE][sS]) ;;
	*) die 'nothing was changed' ;;
	esac
}

main() {
	[[ ($repo_url == http://* || $repo_url == https://*) && $repo_key == *'BEGIN PGP PUBLIC KEY BLOCK'* ]] ||
		die "this is the template of the installer, without a repository and its key; download install.sh from the address where SimplePanel is published"
	[[ $(id -u) == 0 ]] || die "run this as root, for example: curl -fsSL $repo_url/install.sh | sudo bash"
	{ grep -qx 'ID=debian' /etc/os-release && grep -qx 'VERSION_ID="13"' /etc/os-release; } ||
		die "SimplePanel needs Debian 13 (trixie)"
	case $(dpkg --print-architecture) in
	amd64 | arm64) ;;
	*) die "SimplePanel needs an amd64 or arm64 processor" ;;
	esac
	ask_first "$@"

	# apt's messages are read above, so they must be English.
	export DEBIAN_FRONTEND=noninteractive LC_ALL=C.UTF-8
	umask 022
	echo "Adding the package repository of SimplePanel..."
	add_repository
	echo "Installing SimplePanel..."
	run_apt update || die "apt-get update failed (see above); run this again once it works"
	# Nobody can answer a question of dpkg about a configuration file that was changed, and
	# apt must not remove other packages without asking.
	run_apt -o DPkg::Lock::Timeout=600 -o Dpkg::Options::=--force-confdef -o Dpkg::Options::=--force-confold install -y --no-remove simple-panel ||
		die "the package could not be installed (see above); run this again once that is solved"
	# The setup asks its questions on the terminal, not on stdin.
	exec simple-panel setup "$@" </dev/null
}

{ main "$@"; }
