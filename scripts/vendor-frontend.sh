#!/usr/bin/env bash
# Manages the frontend libraries that are committed to this repository.
#
#   vendor-frontend.sh verify                 compare the files with web-vendor.lock
#   vendor-frontend.sh update NAME VERSION    replace a library and record its new sums
#   vendor-frontend.sh outdated               print "name current latest" per outdated library
#   vendor-frontend.sh vulnerable             print "name version advisory" per known vulnerability
#
# Each line of web-vendor.lock is "name version url sha256" and stands for one
# file, internal/web/static/vendor/<name>/<last part of the url>. A library has
# a line for its licence too. The URL contains "@<version>/", which update
# replaces.
#
# Of Bootstrap there is only the licence, because Tabler's CSS contains it. The
# version is the one in Tabler's change log; check it when Tabler is updated.
#
# Must work with the bash 3.2 that ships with macOS.
set -euo pipefail

root=$(cd "$(dirname "$0")/.." && pwd)
lock=$root/web-vendor.lock
vendor=$root/internal/web/static/vendor

die() {
	echo "vendor-frontend.sh: $*" >&2
	exit 1
}

sum() {
	shasum -a 256 "$1" | cut -d' ' -f1
}

fetch() {
	curl --proto '=https' --fail --silent --show-error --location --retry 3 --max-time 60 "$@"
}

is_release() {
	[[ $1 =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]]
}

verify() {
	local name version url want file listed=$'\n' failed=0
	while read -r name version url want; do
		file=$name/${url##*/}
		listed+=$file$'\n'
		if [[ $url != https://*"@$version/"* ]]; then
			echo "$file: the URL does not contain the exact version $version" >&2
			failed=1
		elif [ ! -f "$vendor/$file" ]; then
			echo "$file: missing" >&2
			failed=1
		elif [ "$(sum "$vendor/$file")" != "$want" ]; then
			echo "$file: the checksum differs from web-vendor.lock" >&2
			failed=1
		fi
	done <"$lock"
	while read -r file; do
		file=${file#"$vendor/"}
		if [[ $listed != *$'\n'"$file"$'\n'* ]]; then
			echo "$file: not in web-vendor.lock" >&2
			failed=1
		fi
	done < <(find "$vendor" ! -type d)
	return "$failed"
}

update() {
	local wanted=$1 new=$2 name version url want tmp version_part found=0
	is_release "$new" || die "$new is not a version like 1.2.3"
	tmp=$(mktemp -d)
	# shellcheck disable=SC2064 # tmp is local, so it must be expanded now
	trap "rm -rf '$tmp'" EXIT
	mkdir "$tmp/files"
	while read -r name version url want; do
		if [ "$name" = "$wanted" ]; then
			found=1
			version_part="@$version/"
			url=${url/"$version_part"/"@$new/"}
			version=$new
			fetch -o "$tmp/files/${url##*/}" "$url" </dev/null || die "cannot download $url"
			[ -s "$tmp/files/${url##*/}" ] || die "$url is empty"
			want=$(sum "$tmp/files/${url##*/}")
		fi
		echo "$name $version $url $want" >>"$tmp/lock"
	done <"$lock"
	[ "$found" = 1 ] || die "$wanted is not in web-vendor.lock"
	mkdir -p "$vendor/$wanted"
	cp "$tmp/files/"* "$vendor/$wanted/"
	cp "$tmp/lock" "$lock"
}

# packages prints "name version npm-package" for each library.
packages() {
	local name version url package _
	while read -r name version url _; do
		case $url in
		*/npm/*)
			package=${url#*/npm/}
			echo "$name $version ${package%%"@$version/"*}"
			;;
		esac
	done <"$lock" | sort -u
}

outdated() {
	local name version package latest
	while read -r name version package; do
		latest=$(fetch "https://registry.npmjs.org/$package/latest" </dev/null | jq -er .version) ||
			die "cannot find the latest version of $package"
		is_release "$latest" || die "the latest version of $package is not a release: $latest"
		if [ "$latest" != "$version" ] &&
			[ "$(printf '%s\n' "$version" "$latest" | sort -V | tail -n 1)" = "$latest" ]; then
			echo "$name $version $latest"
		fi
	done < <(packages)
}

vulnerable() {
	local name version package query ids id
	while read -r name version package; do
		query=$(jq -cn --arg name "$package" --arg version "$version" \
			'{package: {name: $name, ecosystem: "npm"}, version: $version}')
		ids=$(fetch --data "$query" https://api.osv.dev/v1/query </dev/null | jq -r '.vulns[]?.id') ||
			die "cannot ask OSV about $package"
		for id in $ids; do
			echo "$name $version $id"
		done
	done < <(packages)
}

case ${1:-}/$# in
verify/1 | outdated/1 | vulnerable/1) "$1" ;;
update/3) update "$2" "$3" ;;
*) die "usage: vendor-frontend.sh verify | update NAME VERSION | outdated | vulnerable" ;;
esac
