#!/usr/bin/env bash
# Builds the signed apt repository of simple-panel, a directory of static files
# that any web server can serve, and install.sh next to it:
#
#   SP_REPO_URL=https://HOST SP_SIGNING_KEY=FINGERPRINT scripts/build-repo.sh package.deb...
#
# SP_REPO_URL     where the directory will be served
# SP_SIGNING_KEY  the fingerprint of the secret key in your gpg that signs it
# SP_EXTRA_KEYS   fingerprints of further public keys that servers are to accept,
#                 separated by spaces; only needed to rotate the key
# SP_KEYRING      the keyring of these keys, if keyring.sh has written it already
# SP_REPLACE_LOST_KEY=yes  publish although the servers, which have the keyring
#                 of the repository in the directory, will refuse the signature
# SP_MOVE_REPOSITORY=yes  publish the repository in the directory for another
#                 address than before
# SP_REPO_DIR     the directory, by default dist/repo
# GNUPGHOME       as for gpg
#
# The three highest versions stay, and older packages are left out. The directory is replaced only
# once the new one is complete, signed and accepted by apt. Nothing else can work
# with it from the beginning to that moment, see lock.sh. The indexes are
# made and checked in throwaway debian:13 containers; signing happens here.
#
# Must work with the bash 3.2 that ships with macOS.
set -euo pipefail

image=debian:13
root=$(cd "$(dirname "$0")/.." && pwd)
# shellcheck source=scripts/lock.sh
source "$root/scripts/lock.sh"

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

out=${SP_REPO_DIR:-$root/dist/repo}
out=${out%/}
work=
trap 'rm -rf "$work"; unlock_repository' EXIT
lock_repository "$out"
[ -d "$out" ] || [ ! -e "$out.previous" ] ||
	die "an earlier run was interrupted; put the repository back first: mv $out.previous $out"
# install.sh gives every new server this address for good. That of a test repository, left
# in the environment, would send them all there.
if [ -f "$out/install.sh" ] && ! grep -qxF "repo_url='$url'" "$out/install.sh"; then
	[ "${SP_MOVE_REPOSITORY:-}" = yes ] || die "$out was published for another address than $url: $(grep '^repo_url=' "$out/install.sh" || true)
Set SP_REPO_URL to that one, or SP_REPO_DIR to the directory that belongs to $url. Only if the
repository moves: SP_MOVE_REPOSITORY=yes, and keep the old address working for the servers that have it."
fi
work=$(cd "$(dirname "$out")" && mktemp -d "$PWD/.repo.XXXXXX")

# This checks that the keys are named by fingerprint, before anything is made.
"$root/scripts/keyring.sh" "$work/keyring.asc"
fingerprint=$(echo "$SP_SIGNING_KEY" | tr a-f A-F)
gpg --batch --list-secret-keys -- "$fingerprint" >/dev/null || die "gpg has no secret key $fingerprint"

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
#
# The containers run as root. Docker on Linux keeps that owner for what they
# write, so they hand it over at the end, also after a failure.
owner=$(id -u):$(id -g)
echo "Downloading apt-ftparchive..."
docker run --rm -i -e OWNER="$owner" -v "$work/tools:/tools" "$image" bash -s <<'CONTAINER'
set -euo pipefail
trap 'chown -R "$OWNER" /tools' EXIT
apt-get -qq update
apt-get -qq install -y --download-only -o Dir::Cache::archives=/tools apt-utils >/dev/null
CONTAINER

echo "Making the indexes..."
docker run --rm -i --network none -e OWNER="$owner" -v "$work:/work" "$image" bash -s <<'CONTAINER'
set -euo pipefail
trap 'chown -R "$OWNER" /work' EXIT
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
versions=$(for file in pool/main/s/simple-panel/*.deb; do file=${file##*/simple-panel_}; echo "${file%_*}"; done | sort -u)
for version in $versions; do
	higher=0
	for other in $versions; do
		! dpkg --compare-versions "$other" gt "$version" || higher=$((higher + 1))
	done
	[ "$higher" -lt 3 ] || {
		echo "Leaving out $version, because only the three highest versions stay."
		rm pool/main/s/simple-panel/simple-panel_"${version}"_*.deb
	}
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
cp "$work/keyring.asc" "$key"
dists=$repo/dists/stable
gpg --yes --local-user "$fingerprint" --digest-algo SHA512 --clearsign -o "$dists/InRelease" "$dists/Release"
gpg --yes --local-user "$fingerprint" --digest-algo SHA512 --armor --detach-sign -o "$dists/Release.gpg" "$dists/Release"
gpg --batch --yes --dearmor -o "$work/keyring.gpg" "$key"
gpgv --keyring "$work/keyring.gpg" "$dists/InRelease"
gpgv --keyring "$work/keyring.gpg" "$dists/Release.gpg" "$dists/Release"

# The servers have the keyring of the previous release: they must accept this one.
if [ -d "$out" ]; then
	# gpgv also succeeds for an expired key, so its verdict is read.
	verdict=
	if gpg --batch --yes --dearmor -o "$work/previous.gpg" "$out/simple-panel-archive-keyring.asc"; then
		verdict=$(gpgv --status-fd 1 --keyring "$work/previous.gpg" "$dists/InRelease") || verdict=
	fi
	if [[ $verdict != *'[GNUPG:] GOODSIG '* ]]; then
		[ "${SP_REPLACE_LOST_KEY:-}" = yes ] || die "servers have the keys of $out, which do not accept this signature.
Sign with the key you used before, or rotate it as docs/releasing.md says. Only if that key is
lost or stolen: SP_REPLACE_LOST_KEY=yes, then run install.sh again on every server."
		echo "WARNING: existing servers will refuse this repository until install.sh is run again on each." >&2
	fi
fi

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
echo "Servers will trust these keys:"
gpg --batch --with-fingerprint --show-keys "$out/simple-panel-archive-keyring.asc"
