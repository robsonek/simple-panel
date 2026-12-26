#!/usr/bin/env bash
# Gets the packages that GitHub has built from a tag, and makes sure that they are what they
# seem to be; release.sh runs this:
#
#   scripts/github-build.sh v1.2.0 COMMIT DIR
#
# COMMIT is what the tag has to be, and DIR gets the packages.
#
# SP_GITHUB_REPO  the repository, by default robsonek/simple-panel
#
# Whoever can push to the repository can have GitHub attest anything: with a workflow of his
# own in a branch, or with a tag for other code. So an attestation only counts if it was made
# by release.yml as it is in COMMIT, for this tag and this commit, on a computer of GitHub.
#
# It changes nothing at GitHub. Must work with the bash 3.2 that ships with macOS.
set -euo pipefail

die() {
	echo "github-build.sh: $*" >&2
	exit 1
}

[ $# -eq 3 ] || die "usage: github-build.sh TAG COMMIT DIR"
tag=$1
commit=$2
out=$3
repo=${SP_GITHUB_REPO:-robsonek/simple-panel}
[[ $repo =~ ^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+$ ]] || die "SP_GITHUB_REPO must be OWNER/REPOSITORY, not $repo"
[[ $commit =~ ^[0-9a-f]{40}$ ]] || die "not a full commit: $commit"
version=$(echo "${tag#v}" | tr - '~')
workflow=release.yml
export GH_HOST=github.com
command -v gh >/dev/null || die "gh is not installed (brew install gh)"
# Older ones take release.yml.x.yml for release.yml, and some succeed without an attestation.
have=$(gh --version | awk 'NR == 1 {print $3}')
if ! [[ $have =~ ^([0-9]+)\.([0-9]+)\. ]] || ((BASH_REMATCH[1] * 1000 + BASH_REMATCH[2] < 2102)); then
	die "gh must be 2.102.0 or newer, and is ${have:-unknown} (brew upgrade gh)"
fi
without="If this release has to do without GitHub: release.sh --without-github, see docs/releasing.md."

# Not commits/tags/..., which GitHub does not find for a tag with a message.
there=$(gh api "repos/$repo/commits/refs/tags/$tag" --jq .sha) ||
	die "GitHub does not answer, or $repo has no tag $tag. If you have not pushed it yet: git push origin $tag
$without"
[ "$there" = "$commit" ] ||
	die "at GitHub, $tag is another commit: $there, and not $commit. If you have not moved the tag, somebody else has: do not publish anything before you know who."

# The newest comes first.
runs=$(gh run list --repo "$repo" --workflow "$workflow" --commit "$commit" --event push \
	--json databaseId,headBranch,status,conclusion \
	--jq '.[] | "\(.databaseId) \(.headBranch) \(.status) \(.conclusion)"') ||
	die "GitHub does not tell what it has built. $without"
run=$(awk -v tag="$tag" '$2 == tag {print; exit}' <<<"$runs")
[ -n "$run" ] || die "GitHub has not built $tag yet. A push of the tag starts that; see https://github.com/$repo/actions/workflows/$workflow"
read -r id _ status conclusion <<<"$run"
url=https://github.com/$repo/actions/runs/$id
[ "$status" = completed ] || die "GitHub is still building $tag ($status). Run this again when it has finished: gh run watch $id --repo $repo"
[ "$conclusion" = success ] || die "the build at GitHub has ended with: $conclusion; see $url"

mkdir -p "$out"
gh run download "$id" --repo "$repo" --name packages --dir "$out" ||
	die "cannot download the packages of $url. GitHub keeps them for 30 days; after that, run all jobs of it again."
for arch in amd64 arm64; do
	package=simple-panel_${version}_$arch.deb
	[ -f "$out/$package" ] || die "GitHub has not built $package, see $url"
	# Without the limit, gh only looks at the newest 30: whoever can run workflows could hide the right one
	# behind others for the same file.
	gh attestation verify "$out/$package" --repo "$repo" --limit 1000 \
		--signer-workflow "$repo/.github/workflows/$workflow" --signer-digest "$commit" \
		--source-ref "refs/tags/$tag" --source-digest "$commit" --deny-self-hosted-runners ||
		die "$package of $url has no attestation that it was built from $tag, commit $commit, by $workflow. Do not publish this version."
done
echo "GitHub has built $tag from $commit: $url"
