#!/usr/bin/env bash
# Writes the public keys that servers are to trust, for the package and for
# install.sh:
#
#   SP_SIGNING_KEY=FINGERPRINT scripts/keyring.sh keyring.asc
#
# SP_SIGNING_KEY  the fingerprint of the key that signs the repository
# SP_EXTRA_KEYS   fingerprints of further keys, separated by spaces
# SP_KEYRING      a file written by this script before, to be checked and copied
#
# Keys are named by their 40-digit fingerprints only: a name or an address can
# match keys of others. The file holds exactly the keys named.
#
# Must work with the bash 3.2 that ships with macOS.
set -euo pipefail

die() {
	echo "keyring.sh: $*" >&2
	exit 1
}

# fingerprint NAME VALUE prints the value in upper case, or fails.
fingerprint() {
	[[ $2 =~ ^[0-9A-Fa-f]{40}$ ]] ||
		die "$1 takes 40-digit fingerprints (gpg --list-keys --with-colons, lines fpr), not \"$2\""
	echo "$2" | tr a-f A-F
}

[ $# -eq 1 ] || die "usage: keyring.sh OUTFILE"
out=$1
[ -n "${SP_SIGNING_KEY:-}" ] || die "set SP_SIGNING_KEY to the fingerprint of the signing key"
keys=$(fingerprint SP_SIGNING_KEY "$SP_SIGNING_KEY")
if [ -n "${SP_EXTRA_KEYS+set}" ]; then
	# -d '' reads all lines; read then reports the end of the input.
	read -r -d '' -a extra <<<"$SP_EXTRA_KEYS" || true
	[ -n "${extra[0]:-}" ] || die "SP_EXTRA_KEYS is set but empty; unset it if there is no further key"
	for key in "${extra[@]}"; do
		key=$(fingerprint SP_EXTRA_KEYS "$key")
		keys="$keys"$'\n'"$key"
	done
fi
keys=$(echo "$keys" | sort -u)

if [ -n "${SP_KEYRING:-}" ]; then
	cp "$SP_KEYRING" "$out"
else
	# shellcheck disable=SC2086 # one argument for each key
	gpg --batch --armor --export-options export-minimal --export $keys >"$out"
fi
# gpg leaves out a key it does not have and still succeeds.
listed=$(gpg --batch --with-colons --show-keys "$out") || die "no keys in the export; gpg has none of: $keys"
found=$(echo "$listed" | awk -F: '/^pub/ {primary = 1} /^sub/ {primary = 0} /^fpr/ && primary {print $10; primary = 0}' | sort -u)
[ "$found" = "$keys" ] || die "the keyring must hold exactly these keys:
$keys
but holds:
${found:-none}"
