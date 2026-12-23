#!/usr/bin/env bash
# Builds the signed apt repository of simple-panel, a directory of static files
# that any web server can serve, and install.sh next to it:
#
#   SP_REPO_URL=https://HOST SP_SIGNING_KEY=FINGERPRINT scripts/build-repo.sh package.deb...
#
# SP_REPO_URL     where the directory will be served
# SP_SIGNING_KEY  the secret key in your gpg that signs it
# SP_EXTRA_KEYS   further public keys that servers are to accept, separated by
#                 spaces; only needed to rotate the key
# SP_REPO_DIR     the directory, by default dist/repo
# GNUPGHOME       as for gpg
#
# Versions already in the directory are kept. The directory is replaced only
# once the new one is complete, signed and accepted by apt. The indexes are
# made and checked in throwaway debian:13 containers; signing happens here.
#
# Must work with the bash 3.2 that ships with macOS.
set -euo pipefail

image=debian:13
root=$(cd "$(dirname "$0")/.." && pwd)

die() {
	echo "build-repo.sh: $*" >&2
	exit 1
}

url=${SP_REPO_URL:-}
url=${url%/}
pattern='^https?://[A-Za-z0-9.-]+(:[0-9]+)?(/[A-Za-z0-9._~-]+)*$'
[[ $url =~ $pattern ]] || die "set SP_REPO_URL to the http(s) address where the repository will be served"
[ -n "${SP_SIGNING_KEY:-}" ] || die "set SP_SIGNING_KEY to the fingerprint of the signing key"
[ $# -gt 0 ] || die "usage: build-repo.sh package.deb..."
for deb in "$@"; do
	[ -f "$deb" ] || die "no package $deb"
done

# The primary fingerprint of the one secret key that the name stands for.
listed=$(gpg --batch --list-secret-keys --with-colons -- "$SP_SIGNING_KEY") ||
	die "gpg has no secret key $SP_SIGNING_KEY"
fingerprint=$(echo "$listed" | awk -F: '/^sec/ {primary = 1} /^fpr/ && primary {print $10; primary = 0}')
[[ $fingerprint =~ ^[0-9A-F]{40}$ ]] || die "SP_SIGNING_KEY must name exactly one secret key"

out=${SP_REPO_DIR:-$root/dist/repo}
out=${out%/}
[ -d "$out" ] || [ ! -e "$out.previous" ] ||
	die "an earlier run was interrupted; put the repository back first: mv $out.previous $out"
mkdir -p "$(dirname "$out")"
work=$(cd "$(dirname "$out")" && mktemp -d "$PWD/.repo.XXXXXX")
trap 'rm -rf "$work"' EXIT
repo=$work/repo
mkdir -p "$repo/pool/main/s/simple-panel" "$work/new" "$work/tools/partial"
n=0
for deb in "$@"; do
	n=$((n + 1))
	cp "$deb" "$work/new/$n.deb"
done
if [ -d "$out" ]; then
	cp -R "$out/pool/." "$repo/pool/"
	for arch in amd64 arm64; do
		old=$out/dists/stable/main/binary-$arch/by-hash
		[ ! -d "$old" ] || {
			mkdir -p "$repo/dists/stable/main/binary-$arch"
			cp -R "$old" "$repo/dists/stable/main/binary-$arch/"
		}
	done
fi

# apt-ftparchive is not in the image. It is downloaded here, with apt's own
# verification, so that the container that makes the indexes needs no network.
echo "Downloading apt-ftparchive..."
docker run --rm -i -v "$work/tools:/tools" "$image" bash -s <<'CONTAINER'
set -euo pipefail
apt-get -qq update
apt-get -qq install -y --download-only -o Dir::Cache::archives=/tools apt-utils >/dev/null
CONTAINER

echo "Making the indexes..."
docker run --rm -i --network none -v "$work:/work" "$image" bash -s <<'CONTAINER'
set -euo pipefail
dpkg -i /work/tools/*.deb >/dev/null
cd /work/repo
for deb in /work/new/*.deb; do
	name=$(dpkg-deb -f "$deb" Package)
	version=$(dpkg-deb -f "$deb" Version)
	arch=$(dpkg-deb -f "$deb" Architecture)
	if [[ $name != simple-panel || ! $version =~ ^[0-9][A-Za-z0-9.+~]*$ || ! $arch =~ ^(amd64|arm64)$ ]]; then
		echo "not a package of simple-panel for amd64 or arm64: $name $version $arch" >&2
		exit 1
	fi
	file=pool/main/s/simple-panel/simple-panel_${version}_$arch.deb
	if [ -e "$file" ]; then
		cmp -s "$deb" "$file" || {
			echo "$version for $arch is already published with other content; publish a higher version" >&2
			exit 1
		}
	else
		cp "$deb" "$file"
	fi
done
for arch in amd64 arm64; do
	dir=dists/stable/main/binary-$arch
	mkdir -p "$dir/by-hash/SHA256"
	apt-ftparchive --arch "$arch" packages pool >"$dir/Packages"
	gzip -9nk "$dir/Packages"
	for file in "$dir/Packages" "$dir/Packages.gz"; do
		hash=$(sha256sum "$file")
		cp "$file" "$dir/by-hash/SHA256/${hash%% *}"
	done
done
apt-ftparchive \
	-o APT::FTPArchive::Release::Origin=simple-panel \
	-o APT::FTPArchive::Release::Label=simple-panel \
	-o APT::FTPArchive::Release::Suite=stable \
	-o APT::FTPArchive::Release::Codename=stable \
	-o APT::FTPArchive::Release::Architectures="amd64 arm64" \
	-o APT::FTPArchive::Release::Components=main \
	-o APT::FTPArchive::Release::Acquire-By-Hash=yes \
	-o APT::FTPArchive::MD5=false \
	-o APT::FTPArchive::SHA1=false \
	-o APT::FTPArchive::SHA512=false \
	release dists/stable >/tmp/Release
cp /tmp/Release dists/stable/Release
CONTAINER

echo "Signing with $fingerprint..."
key=$repo/simple-panel-archive-keyring.asc
# shellcheck disable=SC2086 # several keys are meant
gpg --batch --armor --export-options export-minimal --export "$fingerprint" ${SP_EXTRA_KEYS:-} >"$key"
dists=$repo/dists/stable
gpg --yes --local-user "$fingerprint" --digest-algo SHA512 --clearsign -o "$dists/InRelease" "$dists/Release"
gpg --yes --local-user "$fingerprint" --digest-algo SHA512 --armor --detach-sign -o "$dists/Release.gpg" "$dists/Release"
gpg --batch --yes --dearmor -o "$work/keyring.gpg" "$key"
gpgv --keyring "$work/keyring.gpg" "$dists/InRelease"
gpgv --keyring "$work/keyring.gpg" "$dists/Release.gpg" "$dists/Release"

template=$(cat "$root/install.sh")
template=${template//@SP_REPO_URL@/$url}
template=${template//@SP_REPO_KEY@/$(cat "$key")}
printf '%s\n' "$template" >"$repo/install.sh"

# As a server would: apt checks the signature, the indexes and every package.
echo "Checking the repository with apt..."
docker run --rm -i --network none -v "$repo:/repo:ro" "$image" bash -s <<'CONTAINER'
set -euo pipefail
rm -f /etc/apt/sources.list /etc/apt/sources.list.d/*
echo 'deb [signed-by=/repo/simple-panel-archive-keyring.asc] file:/repo stable main' >/etc/apt/sources.list.d/repo.list
apt=(apt-get -qq -o APT::Architectures::=amd64 -o APT::Architectures::=arm64 -o APT::Sandbox::User=root -o APT::Update::Error-Mode=any)
"${apt[@]}" update
cd /tmp
for deb in /repo/pool/main/s/simple-panel/*.deb; do
	file=${deb##*/}
	version=${file#simple-panel_}
	version=${version%_*}
	arch=${file##*_}
	"${apt[@]}" download "simple-panel:${arch%.deb}=$version"
	cmp "$file" "$deb"
	rm "$file"
done
CONTAINER

chmod -R u=rwX,go=rX "$repo"
rm -rf "$out.previous"
[ ! -d "$out" ] || mv "$out" "$out.previous"
mv "$repo" "$out"
echo "The repository is in $out."
