#!/usr/bin/env bash
# Builds dist/simple-panel_<version>_<arch>.deb; "make deb" runs this.
#
# ARCH     arm64 or amd64, by default that of this machine
# VERSION  version of the package, by default derived from git
# OUT      directory for the package, by default dist
# KEYRING  armoured public keys of the package repository, as install.sh puts
#          them on a server; without it the package ships none
#
# The same commit gives the same file on every computer: Go is the version in go.mod,
# which it downloads if it is another one, and settings for Go do not count.
#
# Must work with the bash 3.2 that ships with macOS.
set -euo pipefail

nfpm=github.com/goreleaser/nfpm/v2/cmd/nfpm@v2.49.2
root=$(cd "$(dirname "$0")/.." && pwd)

die() {
	echo "build-deb.sh: $*" >&2
	exit 1
}

# git_version is the last tag vX.Y.Z, or 0.0.0~ before there is one. A commit
# after it gets the time of the commit appended, so that later ones sort higher.
git_version() {
	local tag stamp version
	stamp=$(TZ=UTC git log -1 --date=format-local:%Y%m%d%H%M%S --format=%cd)
	stamp=$stamp.$(git rev-parse --short=7 HEAD)
	[ -z "$(git status --porcelain)" ] || stamp=$stamp.dirty
	if ! tag=$(git describe --tags --abbrev=0 --match 'v[0-9]*' 2>/dev/null); then
		echo "0.0.0~git$stamp"
		return
	fi
	version=$(echo "${tag#v}" | tr - '~') # a pre-release comes before its release
	if [ "$(git rev-list -n1 "$tag")" = "$(git rev-parse HEAD)" ] && [ "${stamp%.dirty}" = "$stamp" ]; then
		echo "$version"
	else
		echo "$version+git$stamp"
	fi
}

# licences prints those of all code that is built into the program: the Go
# modules it imports, the Go standard library and the frontend libraries.
licences() {
	local modules module version dir file found
	section() {
		printf '\n==== %s ====\n\n' "$1"
		cat "$2"
	}
	echo "Licences of the third-party code in simple-panel."
	modules=$(go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}} {{.Dir}}{{end}}{{end}}' ./cmd/simple-panel | LC_ALL=C sort -u)
	while read -r module version dir; do
		found=
		for file in "$dir"/LICENSE* "$dir"/LICENCE* "$dir"/COPYING* "$dir"/NOTICE* "$dir"/PATENTS*; do
			[ -f "$file" ] || continue
			section "$module $version: ${file##*/}" "$file"
			case ${file##*/} in LICENSE* | LICENCE* | COPYING*) found=1 ;; esac
		done
		[ -n "$found" ] || die "no licence of the module $module"
	done <<<"$modules"
	dir=$(go env GOROOT)
	file=$dir/LICENSE
	[ -f "$file" ] || file=$dir/../LICENSE # where Homebrew puts it
	grep -q 'The Go Authors' "$file" || die "no licence of Go at $file"
	section "Go standard library" "$file"
	for dir in internal/web/static/vendor/*/; do
		dir=${dir%/}
		[ -f "$dir/LICENSE" ] || die "no licence of the frontend library ${dir##*/}"
		section "${dir##*/}" "$dir/LICENSE"
	done
}

cd "$root"
GOTOOLCHAIN=$(awk '$1 == "toolchain" {print $2}' go.mod)
[ -n "$GOTOOLCHAIN" ] || die "go.mod names no toolchain"
export GOTOOLCHAIN GOENV=off GOWORK=off LC_ALL=C
unset GOFLAGS GOAMD64 GOARM64 GOEXPERIMENT GOFIPS140 GODEBUG
# nfpm and another toolchain are secured by the public database of checksums alone.
unset GOPROXY GOSUMDB GONOSUMDB GONOSUMCHECK GOPRIVATE GONOPROXY GOINSECURE
arch=${ARCH:-$(go env GOARCH)}
case $arch in
arm64 | amd64) ;;
*) die "ARCH must be arm64 or amd64, not $arch" ;;
esac
version=${VERSION:-$(git_version)}
[[ $version =~ ^[0-9][A-Za-z0-9.+~]*$ ]] || die "not a version of a Debian package: $version"
out=${OUT:-dist}
package=$out/simple-panel_${version}_$arch.deb
epoch=$(git log -1 --format=%ct)
keyring=${KEYRING:-}
[ -z "$keyring" ] || grep -q 'BEGIN PGP PUBLIC KEY BLOCK' "$keyring" || die "no public key in $keyring"

stage=$(mktemp -d)
trap 'rm -rf "$stage"' EXIT
CGO_ENABLED=0 GOOS=linux GOARCH=$arch go build -trimpath \
	-ldflags "-s -w -buildid= -X main.version=$version" -o "$stage/simple-panel" ./cmd/simple-panel
GOOS=linux GOARCH=$arch licences >"$stage/third-party-licenses"
mkdir -p "$out"
config=packaging/nfpm.yaml
if [ -n "$keyring" ]; then
	# nfpm has no optional files. The list of contents ends the configuration.
	config=$stage/nfpm.yaml
	cp "$keyring" "$stage/keyring.asc"
	cat packaging/nfpm.yaml - >"$config" <<YAML
  - src: \${STAGE}/keyring.asc
    dst: /usr/share/keyrings/simple-panel-archive-keyring.asc
    expand: true
    file_info: {mode: 0644}
YAML
fi
SOURCE_DATE_EPOCH=$epoch ARCH=$arch VERSION=$version STAGE=$stage \
	go run "$nfpm" package --config "$config" --packager deb --target "$package"
